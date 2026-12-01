package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// ErrSnapshotStaticBudget is a content-free startup capacity failure.
var ErrSnapshotStaticBudget = errors.New("control_snapshot_static_budget")

// MaxSnapshotBytes is the fixed whole-response bound (A17.3). A snapshot whose
// encoding exceeds it is refused with a safe error rather than truncated.
const MaxSnapshotBytes = 512 * 1024

// The cached read endpoints; configuration reads use the locked app adapter.
const (
	snapshotPath = "/api/v3/snapshot"
	eventsPath   = "/api/v3/events"
)

// Fixed SSE bounds (A17.3): at most four concurrent subscribers and a write
// that blocks longer than five seconds is disconnected without delaying any
// other subscriber or the data path.
const (
	maxSubscribers    = 4
	defaultWriteLimit = 5 * time.Second
	defaultPollEvery  = time.Second
)

// ErrSnapshotUnavailable means no complete snapshot has been generated yet.
// The REST endpoint maps it to 503 and SSE simply waits for the first one.
var ErrSnapshotUnavailable = errors.New("control: no snapshot is available yet")

// ErrSnapshotTooLarge means a complete snapshot could not be encoded within the
// fixed 512 KiB response bound.
var ErrSnapshotTooLarge = errors.New("control: snapshot exceeds the response size bound")

// SnapshotSource is the only public surface the control handler sees. The app
// producer implements it by returning its immutable cached latest snapshot; the
// handler never queries the store itself.
type SnapshotSource interface {
	Latest(context.Context) (Snapshot, error)
}

// CapacityEstimateHeader is the optional fixed native opt-in for the additive
// estimated_used capacity rate field in snapshot responses. Both the REST
// snapshot read and every complete SSE snapshot frame honor it. An older GUI
// never sends it and keeps the legacy rate shape (used:null without an unknown
// member); an older Core ignores it and the new GUI treats the absent field as
// unknown.
const (
	CapacityEstimateHeader = "X-ModelRouter-Capacity-Estimate"
	CapacityEstimateValue  = "1"
)

// CapacityEstimateRequested reports the fixed native opt-in exactly. A missing,
// duplicate or differently valued header is not an opt-in, so an older strict
// decoder keeps receiving the legacy snapshot shape.
func CapacityEstimateRequested(r *http.Request) bool {
	if r == nil {
		return false
	}
	values := r.Header.Values(CapacityEstimateHeader)
	return len(values) == 1 && values[0] == CapacityEstimateValue
}

// marshalSnapshot encodes one complete snapshot in its widest (opted-in) shape
// and enforces the fixed size bound. REST and SSE share this serializer through
// marshalSnapshotForClient so framing cannot diverge.
func marshalSnapshot(s Snapshot) ([]byte, error) {
	blob, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	if len(blob) > MaxSnapshotBytes {
		return nil, ErrSnapshotTooLarge
	}
	return blob, nil
}

// marshalSnapshotForClient encodes one complete snapshot for a request's
// negotiated shape under the same size bound. A client that did not opt in
// receives the legacy capacity rate shape; the cached snapshot and every slice
// it shares with another reader stay untouched.
func marshalSnapshotForClient(s Snapshot, includeCapacityEstimate bool) ([]byte, error) {
	if !includeCapacityEstimate {
		s = snapshotWithoutCapacityEstimate(s)
	}
	return marshalSnapshot(s)
}

// snapshotWithoutCapacityEstimate projects the legacy rate shape by copying the
// capacity scopes and rates before clearing the additive estimate. The input
// snapshot may be shared by concurrent REST and SSE readers.
func snapshotWithoutCapacityEstimate(s Snapshot) Snapshot {
	if s.Capacity == nil {
		return s
	}
	present := false
	for _, scope := range s.Capacity.Scopes {
		for _, rate := range scope.Rates {
			if rate.EstimatedUsed != nil {
				present = true
				break
			}
		}
		if present {
			break
		}
	}
	if !present {
		return s
	}
	capacity := *s.Capacity
	capacity.Scopes = slices.Clone(s.Capacity.Scopes)
	for i := range capacity.Scopes {
		capacity.Scopes[i].Rates = slices.Clone(capacity.Scopes[i].Rates)
		for j := range capacity.Scopes[i].Rates {
			capacity.Scopes[i].Rates[j].EstimatedUsed = nil
		}
	}
	s.Capacity = &capacity
	return s
}

// Handler is the control handler. It is built once and is safe for
// concurrent use.
type Handler struct {
	providerHealth  func(context.Context, string) (ProviderHealth, error)
	clientActivity  func() ClientActivityReport
	source          SnapshotSource
	token           string
	hostPort        string
	validHost       bool
	pinner          SelectionPinner
	configuration   ConfigurationAPI
	core            *CoreAPI
	modelCatalog    *ModelCatalogAPI
	history         *HistoryAPI
	usage           *UsageAPI
	providerRecency func(context.Context) (ProviderRecency, error)
	usageValue      func(context.Context) (UsageValueResponse, error)
	quota           QuotaReader
	quotaValue      *QuotaValueAPI
	quotaExpiring   *QuotaExpiringAPI
	concurrency     *ConcurrencyAPI
	quotaAuth       *QuotaAuthAPI
	privacy         PrivacyAPI
	processStatus   func() ProcessStatus
	lifecycle       *LifecycleAPI
	imageRefusals   func() []RuntimeImageRefusal
	mutationLease   func() (func(), error)

	subscribers atomic.Int32

	// Test seams. Production values are fixed by NewHandler.
	writeLimit time.Duration
	pollEvery  time.Duration
	now        func() time.Time
}

// NewHandler builds the control handler from the app's SnapshotSource, the
// control token and the configured control host:port. The host is validated
// here; an invalid host or an empty token makes the handler fail closed (every
// request gets 500) instead of silently accepting a wildcard bind.
func NewHandler(source SnapshotSource, controlToken, allowedHostPort string) http.Handler {
	return &Handler{
		source:     source,
		token:      controlToken,
		hostPort:   allowedHostPort,
		validHost:  canonicalLoopback(allowedHostPort),
		writeLimit: defaultWriteLimit,
		pollEvery:  defaultPollEvery,
		now:        time.Now,
	}
}

// WithMutationAdmission binds the app's lifecycle gate to the additional
// stateful control features. Selection/configuration keep their typed callback
// leases; ordinary snapshot, SSE and health observations never acquire one.
func WithMutationAdmission(h http.Handler, enter func() (func(), error)) http.Handler {
	h.(*Handler).mutationLease = enter
	return h
}

func (h *Handler) enterMutation() (func(), error) {
	if h.mutationLease == nil {
		return func() {}, nil
	}
	return h.mutationLease()
}

// ServeHTTP does not use ServeMux: mutation paths are matched without cleaning
// or redirects. Both reads and writes share the same authentication boundary.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.lifecycle != nil && isLifecyclePath(r.URL.Path) && r.RequestURI != r.URL.Path {
		if r.URL.RawQuery != "" {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
		} else {
			h.writeError(w, http.StatusNotFound, "not_found")
		}
		return
	}
	// Namespace recognition here is only for safe rejection of malformed raw
	// spellings. PrivacyRoute below never accepts a cleaned/decoded variant.
	segments := strings.FieldsFunc(r.URL.Path, func(c rune) bool { return c == '/' })
	if len(segments) >= 3 && segments[0] == "api" && segments[1] == "v3" && segments[2] == "privacy" {
		path, methods := PrivacyRoute(r.RequestURI)
		if path == "" {
			WritePrivacyError(w, 404, "not_found")
			return
		}
		if !h.validHost || h.source == nil || h.token == "" {
			WritePrivacyError(w, 500, "control_unavailable")
			return
		}
		if !strings.Contains(", "+methods+", ", ", "+r.Method+", ") {
			w.Header().Set("Allow", methods)
			WritePrivacyError(w, 405, "method_not_allowed")
			return
		}
		if !hostAllowed(r, h.hostPort) || !originAllowed(r, h.hostPort) {
			WritePrivacyError(w, 403, "forbidden")
			return
		}
		token, ok := bearerToken(r.Header)
		if !ok || !constantTimeEqual(token, h.token) {
			WritePrivacyError(w, 401, "unauthorized")
			return
		}
		if h.privacy == nil {
			WritePrivacyError(w, 503, "privacy_configuration_unavailable")
			return
		}
		if r.Method != http.MethodGet {
			end, err := h.enterMutation()
			if err != nil {
				WritePrivacyError(w, http.StatusServiceUnavailable, "router_draining")
				return
			}
			defer end()
		}
		h.privacy.ServePrivacy(w, r)
		return
	}
	endpoint := selectionEndpoint(r.RequestURI)
	model := modelEndpoint(r.RequestURI)
	isConfig := r.RequestURI == configPath
	isHistory := isHistoryPath(r.RequestURI)
	isUsage := isUsagePath(r.RequestURI)
	isConcurrency := isConcurrencyPath(r)
	isProviderRecency := r.RequestURI == ProviderRecencyPath
	isUsageValue := r.RequestURI == UsageValuePath
	catalogWant := catalogMethod(r.RequestURI)
	isFailover := isFailoverPath(r.RequestURI)
	isRoutingExtensions := r.RequestURI == RoutingExtensionsPath
	isActivity := r.RequestURI == ClientActivityPath
	isImageRefusals := r.RequestURI == RuntimeImageRefusalsPath
	isProcessStatus := r.RequestURI == ProcessStatusPath
	isPreview := r.URL.RequestURI() == routingPreviewPath
	quotaProvider, refreshQuota := quotaEndpoint(r.RequestURI)
	isQuotaValue := isQuotaValuePath(r)
	isQuotaExpiring := isQuotaExpiringPath(r)
	quotaAuthProvider, quotaAuthAction, isQuotaAuth := quotaAuthEndpoint(r.RequestURI)
	writeError := h.writeError
	if strings.HasPrefix(r.URL.Path, "/api/v3/endpoints/") {
		writeError = func(w http.ResponseWriter, status int, code string) {
			h.writeSelectionError(w, status, code, "the control request is not allowed")
		}
	}
	if !h.validHost || h.source == nil || h.token == "" {
		writeError(w, http.StatusInternalServerError, "control_unavailable")
		return
	}
	if endpoint != "" {
		if r.Method != http.MethodPost && r.Method != http.MethodDelete {
			w.Header().Set("Allow", "POST, DELETE")
			h.writeSelectionError(w, 405, "method_not_allowed", "the method must be POST or DELETE")
			return
		}
	} else if model != "" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeSelectionError(w, 405, "method_not_allowed", "the method must be POST")
			return
		}
	} else if quotaProvider != "" {
		method := http.MethodGet
		if refreshQuota {
			method = http.MethodPost
		}
		if r.Method != method {
			w.Header().Set("Allow", method)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
	} else if isQuotaValue {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
	} else if isQuotaExpiring {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
	} else if isQuotaAuth {
		allow := quotaAuthMethods(quotaAuthAction)
		if quotaAuthAction == "" {
			allow = "GET, DELETE"
			if r.Method != http.MethodGet && r.Method != http.MethodDelete {
				w.Header().Set("Allow", allow)
				h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
				return
			}
		} else if r.Method != allow {
			w.Header().Set("Allow", allow)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
	} else if isActivity || isFailover || isProcessStatus || isImageRefusals || isRoutingExtensions {
		if r.Method != "GET" {
			w.Header().Set("Allow", "GET")
			h.writeError(w, 405, "method_not_allowed")
			return
		}
	} else if catalogWant != "" {
		if r.Method != catalogWant {
			w.Header().Set("Allow", catalogWant)
			h.writeError(w, 405, "method_not_allowed")
			return
		}
	} else if isHistory {
		want := "GET"
		if r.RequestURI == HistoryQueryPath {
			want = "POST"
		}
		if r.Method != want {
			w.Header().Set("Allow", want)
			h.writeError(w, 405, "method_not_allowed")
			return
		}
	} else if isProviderRecency || isUsageValue {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
	} else if isUsage {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
	} else if isConcurrency {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
	} else if isConfig {
		if r.Method != http.MethodGet && r.Method != http.MethodPut {
			w.Header().Set("Allow", "GET, PUT")
			h.writeSelectionError(w, 405, "method_not_allowed", "the method must be GET or PUT")
			return
		}
	} else if isPreview {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			h.writeConfigError(w, &ConfigError{Status: 405, Code: "method_not_allowed", Message: "the method must be POST"})
			return
		}
	} else {
		switch r.URL.Path {
		case "/api/v3/core/shutdown":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				h.writeError(w, 405, "method_not_allowed")
				return
			}
		case "/api/v3/core/logs":
			if r.Method != http.MethodGet {
				h.methodNotAllowed(w)
				return
			}
		case snapshotPath:
			if r.Method != http.MethodGet {
				h.methodNotAllowed(w)
				return
			}
		case eventsPath:
			if r.Method != http.MethodGet {
				h.methodNotAllowed(w)
				return
			}
		case lifecyclePath:
			if h.lifecycle == nil {
				writeError(w, http.StatusNotFound, "not_found")
				return
			}
			if r.Method != http.MethodGet {
				h.methodNotAllowed(w)
				return
			}
		case stopIdlePath, activatePath:
			if h.lifecycle == nil {
				writeError(w, http.StatusNotFound, "not_found")
				return
			}
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
				return
			}
		case routingPreviewPath:
			// A query or suffix is not the exact raw preview path.
			writeError(w, http.StatusNotFound, "not_found")
			return
		default:
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
	}

	if !hostAllowed(r, h.hostPort) || !originAllowed(r, h.hostPort) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	token, ok := bearerToken(r.Header)
	if !ok || !constantTimeEqual(token, h.token) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	// Read-only status and device-authorization polls must not keep a natural-
	// idle reservation alive. Explicit auth actions and quota refreshes own
	// their mutation lease through the complete HTTP response.
	quotaAuthMutation := isQuotaAuth && (r.Method == http.MethodDelete || quotaAuthAction == "start" || quotaAuthAction == "confirm" || quotaAuthAction == "cancel")
	// Catalog refresh owns admission on its actual singleflight worker, so a
	// canceled or duplicate HTTP waiter never ends or adds business activity.
	if quotaAuthMutation || refreshQuota {
		end, err := h.enterMutation()
		if err != nil {
			h.writeError(w, http.StatusServiceUnavailable, "router_draining")
			return
		}
		defer end()
	}
	if isFailover {
		h.serveFailover(w, r)
		return
	}
	if isRoutingExtensions {
		h.serveRoutingExtensions(w, r)
		return
	}
	if isActivity {
		h.serveClientActivity(w, r)
		return
	}
	if isImageRefusals {
		h.serveRuntimeImageRefusals(w, r)
		return
	}
	if isProcessStatus {
		h.serveProcessStatus(w, r)
		return
	}
	if catalogWant != "" {
		h.serveCatalog(w, r)
		return
	}
	if isHistory {
		h.serveHistory(w, r)
		return
	}
	if isProviderRecency {
		h.serveProviderRecency(w, r)
		return
	}
	if isUsageValue {
		h.serveUsageValue(w, r)
		return
	}
	if isUsage {
		h.serveUsage(w, r)
		return
	}
	if isConcurrency {
		h.serveConcurrency(w, r)
		return
	}
	if endpoint != "" {
		h.serveSelection(w, r, endpoint)
		return
	}
	if h.lifecycle != nil && isLifecyclePath(r.URL.Path) {
		h.serveLifecycle(w, r)
		return
	}
	if quotaProvider != "" {
		h.serveQuota(w, r, quotaProvider, refreshQuota)
		return
	}
	if isQuotaValue {
		h.serveQuotaValue(w, r)
		return
	}
	if isQuotaExpiring {
		h.serveQuotaExpiring(w, r)
		return
	}
	if isQuotaAuth {
		h.serveQuotaAuth(w, r, quotaAuthProvider, quotaAuthAction)
		return
	}
	if r.URL.Path == "/api/v3/core/shutdown" || r.URL.Path == "/api/v3/core/logs" {
		h.serveCore(w, r)
		return
	}
	if model != "" {
		h.serveModel(w, r, model)
		return
	}
	if isConfig {
		h.serveConfiguration(w, r)
		return
	}
	if isPreview {
		h.serveRoutingPreview(w, r)
		return
	}
	if r.URL.Path == eventsPath {
		h.serveEvents(w, r)
		return
	}
	h.serveSnapshot(w, r)
}

// serveSnapshot returns the cached latest snapshot. Before the first snapshot
// is available it reports 503; it never queries the database itself.
func (h *Handler) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	snapshot, err := h.source.Latest(r.Context())
	if err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "snapshot_unavailable")
		return
	}
	blob, err := marshalSnapshotForClient(snapshot, CapacityEstimateRequested(r))
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "snapshot_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}

// methodNotAllowed answers a write attempt on a known path without touching any
// state.
func (h *Handler) methodNotAllowed(w http.ResponseWriter) {
	w.Header().Set("Allow", http.MethodGet)
	h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
}

// writeError writes the one bounded control error shape. It never echoes a
// token, host or request value.
func (h *Handler) writeError(w http.ResponseWriter, status int, code string) {
	body, err := json.Marshal(map[string]any{
		"error": map[string]string{"code": code},
	})
	if err != nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
