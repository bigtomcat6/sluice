package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/store"
)

const (
	UsageSummaryPath      = "/api/v3/usage/summary"
	UsageQueryPath        = "/api/v3/usage/requests/query"
	MaxUsageRequestBytes  = 8 << 10
	MaxUsageResponseBytes = 256 << 10
	// MaxUsageSummaryResponseBytes covers a full 1000-day day-bucket series.
	// Only the summary grows: the page, calendar and cache envelopes keep the
	// original 256 KiB budget.
	MaxUsageSummaryResponseBytes = 2 << 20
)

// UsagePageQuery is the strict page request body. The query is normally the
// resolved_query returned by the previous usage response, so a relative range
// never moves while paging. An omitted limit means 50; an omitted cursor means
// the first page.
type UsagePageQuery struct {
	Query  store.UsageQuery `json:"query"`
	Limit  int              `json:"limit,omitempty"`
	Cursor string           `json:"cursor,omitempty"`
}

// UsageCoverage states what the read can prove, not what retention might imply.
// DetailFrom/To are the effective per-request drill interval; they are not
// evidence that pre-migration history was complete.
type UsageCoverage struct {
	DetailRetentionHours int    `json:"detail_retention_hours"`
	TerminalCap          *int   `json:"terminal_cap"`
	HistoryRetentionDays int    `json:"history_retention_days"`
	Live                 bool   `json:"live"`
	Completeness         string `json:"completeness"`
	Evidence             string `json:"evidence"`
	DetailFromMS         int64  `json:"detail_from_ms"`
	DetailToMS           int64  `json:"detail_to_ms"`
}

// UsageCacheInfo identifies the timezone and source revisions behind a summary
// read. StatsVersion versions the metric meaning, not the request schema.
type UsageCacheInfo struct {
	Timezone     string `json:"timezone"`
	StatsVersion int    `json:"stats_version"`
	DataVersion  string `json:"data_version"`
}

// UsageMeta is the common header of both usage responses. Keep every field
// explicit on the response types so the wire stays flat without dropping a
// nullable or time field.
type UsageMeta struct {
	ServerEpoch   string           `json:"server_epoch"`
	QueryIdentity string           `json:"query_identity"`
	ResolvedFrom  string           `json:"resolved_from"`
	ResolvedTo    string           `json:"resolved_to"`
	Timezone      string           `json:"timezone"`
	ReadStarted   string           `json:"read_started"`
	ReadFinished  string           `json:"read_finished"`
	ResolvedQuery store.UsageQuery `json:"resolved_query"`
	Coverage      UsageCoverage    `json:"coverage"`
}

type UsageSummary struct {
	ServerEpoch   string              `json:"server_epoch"`
	QueryIdentity string              `json:"query_identity"`
	ResolvedFrom  string              `json:"resolved_from"`
	ResolvedTo    string              `json:"resolved_to"`
	Timezone      string              `json:"timezone"`
	ReadStarted   string              `json:"read_started"`
	ReadFinished  string              `json:"read_finished"`
	ResolvedQuery store.UsageQuery    `json:"resolved_query"`
	Coverage      UsageCoverage       `json:"coverage"`
	Metrics       store.UsageMetrics  `json:"metrics"`
	Series        []store.UsageSeries `json:"series"`
	Providers     store.UsageRanking  `json:"providers"`
	Models        store.UsageRanking  `json:"models"`
	Endpoints     store.UsageRanking  `json:"endpoints"`
	Approx        bool                `json:"approx"`
	Cache         UsageCacheInfo      `json:"cache"`
}

type UsageRequestRow struct {
	Request                    RoutingRequest          `json:"request"`
	MatchingUnits              []store.UsageUnitView   `json:"matching_units"`
	Metrics                    store.UsageMetrics      `json:"metrics"`
	LogicalElapsedMS           *int64                  `json:"logical_elapsed_ms"`
	LogicalElapsedAvailability store.UsageAvailability `json:"logical_elapsed_availability"`
}

type UsageRequestPage struct {
	ServerEpoch   string            `json:"server_epoch"`
	QueryIdentity string            `json:"query_identity"`
	ResolvedFrom  string            `json:"resolved_from"`
	ResolvedTo    string            `json:"resolved_to"`
	Timezone      string            `json:"timezone"`
	ReadStarted   string            `json:"read_started"`
	ReadFinished  string            `json:"read_finished"`
	ResolvedQuery store.UsageQuery  `json:"resolved_query"`
	Coverage      UsageCoverage     `json:"coverage"`
	Items         []UsageRequestRow `json:"items"`
	NextCursor    *string           `json:"next_cursor"`
}

type UsageAPI struct {
	Calendar func(context.Context, store.UsageCalendarQuery) (UsageCalendar, error)
	Summary  func(context.Context, store.UsageQuery) (UsageSummary, error)
	Query    func(context.Context, UsagePageQuery) (UsageRequestPage, error)
	Cache    func(context.Context, UsageCacheQuery) (UsageCacheStatus, error)
}

func WithUsage(h http.Handler, api UsageAPI) http.Handler {
	h.(*Handler).usage = &api
	return h
}

func isUsagePath(raw string) bool {
	return raw == UsageSummaryPath || raw == UsageQueryPath || raw == UsageCalendarPath || raw == UsageCachePath
}

func (h *Handler) serveUsage(w http.ResponseWriter, r *http.Request) {
	if h.usage == nil {
		h.writeError(w, http.StatusNotFound, "usage_unsupported")
		return
	}
	var result any
	var err error
	if r.RequestURI == UsageCalendarPath {
		if h.usage.Calendar == nil {
			h.writeError(w, http.StatusNotFound, "usage_unsupported")
			return
		}
		raw, ok := h.readUsageBody(w, r)
		if !ok {
			return
		}
		var query store.UsageCalendarQuery
		if configShape(raw, reflect.TypeFor[store.UsageCalendarQuery](), "request") != nil || json.Unmarshal(raw, &query) != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		result, err = h.usage.Calendar(r.Context(), query)
	} else if r.RequestURI == UsageSummaryPath {
		if h.usage.Summary == nil {
			h.writeError(w, http.StatusNotFound, "usage_unsupported")
			return
		}
		raw, ok := h.readUsageBody(w, r)
		if !ok {
			return
		}
		var query store.UsageQuery
		if configShape(raw, reflect.TypeFor[store.UsageQuery](), "request") != nil || json.Unmarshal(raw, &query) != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		result, err = h.usage.Summary(r.Context(), query)
	} else if r.RequestURI == UsageCachePath {
		if h.usage.Cache == nil {
			h.writeError(w, http.StatusNotFound, "usage_unsupported")
			return
		}
		raw, ok := h.readUsageBody(w, r)
		if !ok {
			return
		}
		var query UsageCacheQuery
		if configShape(raw, reflect.TypeFor[UsageCacheQuery](), "request") != nil || json.Unmarshal(raw, &query) != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		query.IncludeDetails = usageCacheDetailsRequested(r)
		status, cacheErr := h.usage.Cache(r.Context(), query)
		if cacheErr == nil {
			if query.IncludeDetails {
				sanitizeUsageCacheStatusDetails(&status)
			} else {
				stripUsageCacheStatusDetails(&status)
			}
		}
		result, err = status, cacheErr
	} else {
		if h.usage.Query == nil {
			h.writeError(w, http.StatusNotFound, "usage_unsupported")
			return
		}
		raw, ok := h.readUsageBody(w, r)
		if !ok {
			return
		}
		var query UsagePageQuery
		if configShape(raw, reflect.TypeFor[UsagePageQuery](), "request") != nil || json.Unmarshal(raw, &query) != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if _, present := fields["limit"]; present {
			if query.Limit < 1 || query.Limit > 100 {
				h.writeError(w, http.StatusBadRequest, "invalid_request")
				return
			}
		} else {
			query.Limit = 50
		}
		if len(query.Cursor) > 2048 {
			h.writeError(w, http.StatusBadRequest, "invalid_cursor")
			return
		}
		result, err = h.usage.Query(r.Context(), query)
	}
	if err != nil {
		var configError *ConfigError
		if errors.As(err, &configError) && configError != nil {
			h.writeConfigError(w, configError)
			return
		}
		h.writeError(w, http.StatusServiceUnavailable, "usage_unavailable")
		return
	}
	blob, err := json.Marshal(result)
	if err != nil || len(blob) > usageResponseLimit(r.RequestURI) {
		h.writeError(w, http.StatusServiceUnavailable, "usage_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob)
}

func usageResponseLimit(path string) int {
	if path == UsageSummaryPath {
		return MaxUsageSummaryResponseBytes
	}
	return MaxUsageResponseBytes
}

// usageCacheDetailsRequested reports the fixed native opt-in exactly. A missing,
// duplicate or differently valued header is simply not an opt-in request, so an
// older GUI keeps receiving the legacy envelope.
func usageCacheDetailsRequested(r *http.Request) bool {
	values := r.Header.Values(usageCacheDetailsHeader)
	return len(values) == 1 && values[0] == usageCacheDetailsValue
}

func (h *Handler) readUsageBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		h.writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type")
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxUsageRequestBytes+1))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	if len(raw) > MaxUsageRequestBytes {
		h.writeError(w, http.StatusRequestEntityTooLarge, "request_too_large")
		return nil, false
	}
	if len(raw) == 0 || !utf8.Valid(raw) || !configUnicode(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request")
		return nil, false
	}
	return raw, true
}
