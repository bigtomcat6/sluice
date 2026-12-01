package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"sluice/internal/concurrency"
)

const (
	// ConcurrencyPath is the one read-only per-account concurrency route.
	ConcurrencyPath = "/api/v3/usage/concurrency"
	// MaxConcurrencyQueryBytes keeps the strict GET query tiny.
	MaxConcurrencyQueryBytes = 512
	// MaxConcurrencyResponseBytes bounds the fixed 16-tier/52-bucket envelope.
	MaxConcurrencyResponseBytes = 64 << 10
	// concurrencyMaxDayAgeMS is the exact (now-26h, now] day-start bound.
	concurrencyMaxDayAgeMS = int64(26 * time.Hour / time.Millisecond)
	concurrencyTimeLayout  = "2006-01-02T15:04:05.000Z"
)

var (
	concurrencyIDPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	concurrencyTimePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z$`)
)

// ConcurrencyQuery is one validated account detail read.
type ConcurrencyQuery struct {
	Provider   string
	DayStartMS int64
}

// ConcurrencyAPI is the read-only data boundary. Choices lists accounts with
// counted traffic; Detail owns the store read and the current configured cap.
type ConcurrencyAPI struct {
	Choices func(context.Context) ([]concurrency.Choice, error)
	Detail  func(context.Context, ConcurrencyQuery) (concurrency.Detail, error)
}

// ConcurrencyResponse keeps one envelope for discovery and detail. An empty
// legal array is [] and the unused side is null.
type ConcurrencyResponse struct {
	Choices []concurrency.Choice `json:"choices"`
	Detail  *concurrency.Detail  `json:"detail"`
}

// WithConcurrency attaches the concurrency read path. It changes no existing
// usage, quota, routing or sampler behavior.
func WithConcurrency(h http.Handler, api ConcurrencyAPI) http.Handler {
	h.(*Handler).concurrency = &api
	return h
}

func isConcurrencyPath(r *http.Request) bool {
	raw := r.RequestURI
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	return raw == ConcurrencyPath
}

func (h *Handler) serveConcurrency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	api := h.concurrency
	if api == nil || api.Choices == nil && api.Detail == nil {
		h.writeError(w, http.StatusNotFound, "concurrency_unsupported")
		return
	}
	if r.ContentLength != 0 {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if len(r.URL.RawQuery) > MaxConcurrencyQueryBytes {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if r.URL.RawQuery == "" {
		if api.Choices == nil {
			h.writeError(w, http.StatusNotFound, "concurrency_unsupported")
			return
		}
		choices, err := api.Choices(r.Context())
		if err != nil {
			h.writeConcurrencyError(w, err)
			return
		}
		if choices == nil {
			choices = []concurrency.Choice{}
		}
		h.writeConcurrencyJSON(w, ConcurrencyResponse{Choices: choices})
		return
	}
	if api.Detail == nil {
		h.writeError(w, http.StatusNotFound, "concurrency_unsupported")
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	query, ok := h.parseConcurrencyQuery(values)
	if !ok {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	detail, err := api.Detail(r.Context(), query)
	if err != nil {
		h.writeConcurrencyError(w, err)
		return
	}
	h.writeConcurrencyJSON(w, ConcurrencyResponse{Choices: []concurrency.Choice{}, Detail: &detail})
}

func (h *Handler) writeConcurrencyJSON(w http.ResponseWriter, response ConcurrencyResponse) {
	blob, err := json.Marshal(response)
	if err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "concurrency_unavailable")
		return
	}
	if len(blob) > MaxConcurrencyResponseBytes {
		h.writeError(w, http.StatusServiceUnavailable, "concurrency_too_large")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}

func (h *Handler) writeConcurrencyError(w http.ResponseWriter, err error) {
	var controlError *ConfigError
	if errors.As(err, &controlError) && controlError != nil &&
		controlError.Status >= 400 && controlError.Status <= 599 && controlError.Code != "" {
		h.writeError(w, controlError.Status, controlError.Code)
		return
	}
	h.writeError(w, http.StatusServiceUnavailable, "concurrency_unavailable")
}

// parseConcurrencyQuery accepts exactly provider and day_start, each once. The
// pair travels together and day_start must be a canonical UTC millisecond
// instant inside (now-26h, now].
func (h *Handler) parseConcurrencyQuery(values url.Values) (ConcurrencyQuery, bool) {
	var query ConcurrencyQuery
	if len(values) != 2 {
		return query, false
	}
	for key, items := range values {
		if len(items) != 1 {
			return query, false
		}
		switch key {
		case "provider", "day_start":
		default:
			return query, false
		}
	}
	provider, hasProvider := values["provider"]
	dayStart, hasDayStart := values["day_start"]
	if !hasProvider || !hasDayStart || !concurrencyIDPattern.MatchString(provider[0]) {
		return query, false
	}
	startMS, ok := parseConcurrencyTime(dayStart[0])
	if !ok {
		return query, false
	}
	nowMS := h.concurrencyNow().UnixMilli()
	if startMS > nowMS || startMS <= nowMS-concurrencyMaxDayAgeMS {
		return query, false
	}
	return ConcurrencyQuery{Provider: provider[0], DayStartMS: startMS}, true
}

func parseConcurrencyTime(raw string) (int64, bool) {
	if !concurrencyTimePattern.MatchString(raw) {
		return 0, false
	}
	parsed, err := time.Parse(concurrencyTimeLayout, raw)
	if err != nil || parsed.UTC().Format(concurrencyTimeLayout) != raw {
		return 0, false
	}
	return parsed.UnixMilli(), true
}

func (h *Handler) concurrencyNow() time.Time {
	if h.now != nil {
		return h.now().UTC()
	}
	return time.Now().UTC()
}
