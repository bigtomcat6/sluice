package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

const HistoryQueryPath = "/api/v3/history/requests/query"
const HistoryRejectionsPath = "/api/v3/history/rejections"
const MaxHistoryPageBytes = 256 << 10

// MaxHistoryDetailBytes bounds only the single-request detail response. An
// unlimited route may record many attempts, while the list and snapshot bounds
// stay unchanged.
const MaxHistoryDetailBytes = 32 << 20
const MaxHistoryRejectionsBytes = 64 << 10
const MaxHistoryRejectionItems = 50
const MaxHistoryDiagnosticRecords = 5

var historyDetailPath = regexp.MustCompile(`^/api/v3/history/requests/([0-9a-f]{32})$`)
var historyDiagnosticID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// maxHistoryObservedMS is the largest date JavaScript can represent; a larger
// observed_at_ms would be rounded or become Invalid Date in the client.
const maxHistoryObservedMS = int64(8640000000000000)

type HistoryQuery struct {
	Limit       int    `json:"limit,omitempty"`
	Cursor      string `json:"cursor,omitempty"`
	From        string `json:"from,omitempty"`
	To          string `json:"to,omitempty"`
	Endpoint    string `json:"endpoint,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	SessionHash string `json:"session_hash,omitempty"`
	Status      string `json:"status,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
}
type HistoryCoverage struct {
	RetentionDays int  `json:"configured_retention_days"`
	TerminalCap   int  `json:"terminal_cap"`
	Live          bool `json:"live"`
}
type HistoryPage struct {
	ServerEpoch string           `json:"server_epoch"`
	AsOf        string           `json:"as_of"`
	Items       []RoutingRequest `json:"items"`
	NextCursor  *string          `json:"next_cursor"`
	Coverage    HistoryCoverage  `json:"coverage"`
}
type HistoryAttempt struct {
	ResponseModel  *HistoryResponseModel `json:"response_model,omitempty"`
	RequestID      string                `json:"-"`
	Number         int64                 `json:"number"`
	Provider       string                `json:"provider"`
	Model          string                `json:"model"`
	UpstreamModel  string                `json:"upstream_model"`
	ConfigRevision string                `json:"config_revision"`
	Reason         string                `json:"reason"`
	StartedAtMS    int64                 `json:"started_at_ms"`
	FinishedAtMS   *int64                `json:"finished_at_ms"`
	RecoveredAtMS  *int64                `json:"recovered_at_ms"`
	TTFTMS         *int64                `json:"ttft_ms"`
	UpstreamStatus *int64                `json:"upstream_status"`
	Status         string                `json:"status"`
	ErrorCode      *string               `json:"error_code"`
	CommitState    string                `json:"downstream_commit_state"`
	PromptTokens   *int64                `json:"prompt_tokens"`
	CachedTokens   *int64                `json:"cached_tokens"`
	OutputTokens   *int64                `json:"output_tokens"`
	UsageState     *string               `json:"usage_state"`
	// The trial answer facts stay optional and nullable: an absent field is an
	// older producer/row, an explicit null is a known-unknown observation. They
	// never participate in the existing all-attempt usage completeness rule.
	ReasoningTokens    *int64 `json:"reasoning_tokens,omitempty"`
	FirstTextAtMS      *int64 `json:"first_text_at_ms,omitempty"`
	AnswerGenerationMS *int64 `json:"answer_generation_ms,omitempty"`
	// DispatchStarted is the single-dispatch transport observation. It is
	// nullable because recovery and pre-observation rows remain unknown.
	DispatchStarted *bool `json:"dispatch_started"`
	// FirstTokenDeadlineMS is the effective first-token deadline of this attempt;
	// UpstreamWhole records a whole-upstream dispatch. Both are omitted when
	// unknown or not applicable.
	FirstTokenDeadlineMS *int64 `json:"first_token_deadline_ms,omitempty"`
	UpstreamWhole        *bool  `json:"upstream_whole,omitempty"`
	// UpstreamError is the memory-only original upstream error message of this
	// attempt. It exists only in detail and only while the server-side cache
	// holds it; it is never persisted, listed, snapshotted or exported.
	UpstreamError *HistoryUpstreamError `json:"upstream_error,omitempty"`
}

// HistoryUpstreamError is the detail-only recent failure message. Both fields
// are required whenever the object is present.
type HistoryUpstreamError struct {
	Message   string `json:"message"`
	Truncated bool   `json:"truncated"`
}

// HistoryDiagnostic is one content-free local failure observation. Every string
// is a closed enum, the HTTP status is optional, and the dispatch/commit
// observations keep unknown distinct from no. It never carries upstream text.
type HistoryDiagnostic struct {
	AttemptNo           int    `json:"attempt_no"`
	Stage               string `json:"stage"`
	Reason              string `json:"reason"`
	Source              string `json:"source"`
	ObservedAtMS        int64  `json:"observed_at_ms"`
	UpstreamHTTP        *int   `json:"upstream_http,omitempty"`
	DownstreamHTTP      *int   `json:"downstream_http,omitempty"`
	DispatchStarted     *bool  `json:"dispatch_started,omitempty"`
	DownstreamCommitted *bool  `json:"downstream_committed,omitempty"`
}

// HistoryDiagnostics is the optional history-detail sidecar. available means
// every expected failure row was read; partial means some were missing;
// unavailable means none could be read or the evidence is no longer visible.
type HistoryDiagnostics struct {
	State   string              `json:"state"`
	Records []HistoryDiagnostic `json:"records"`
}

// HistoryRejection is one standalone ordinary prehistory rejection. It has no
// main-history parent, so the Core-generated diagnostic id is its only handle.
type HistoryRejection struct {
	DiagnosticID   string `json:"diagnostic_id"`
	Stage          string `json:"stage"`
	Reason         string `json:"reason"`
	Source         string `json:"source"`
	ObservedAtMS   int64  `json:"observed_at_ms"`
	UpstreamHTTP   *int   `json:"upstream_http,omitempty"`
	DownstreamHTTP *int   `json:"downstream_http,omitempty"`
}

// HistoryRejections is the bounded rejection list. AsOf is the read time and
// Items never exceeds MaxHistoryRejectionItems.
type HistoryRejections struct {
	AsOf  string             `json:"as_of"`
	Items []HistoryRejection `json:"items"`
}
type AttemptUsageTotal struct {
	Known        bool   `json:"known"`
	PromptTokens *int64 `json:"prompt_tokens"`
	CachedTokens *int64 `json:"cached_tokens"`
	OutputTokens *int64 `json:"output_tokens"`
}
type HistoryDetail struct {
	ResponseModel   *HistoryResponseModel `json:"response_model,omitempty"`
	Diagnostics     *HistoryDiagnostics   `json:"diagnostics,omitempty"`
	Skips           []store.FailoverSkip  `json:"skips"`
	AttemptUsage    *AttemptUsageTotal    `json:"attempt_usage"`
	Request         RoutingRequest        `json:"request"`
	Decision        store.DecisionTrace   `json:"decision"`
	Attempts        []HistoryAttempt      `json:"attempts"`
	DispatchStarted *bool                 `json:"dispatch_started"`
}

// HistoryResponseModel compares upstream declarations with the dispatched name.
// It is diagnostic only and does not authenticate the server's underlying model.
type HistoryResponseModel struct {
	ReturnedModel    string `json:"returned_model"`
	ConflictingModel string `json:"conflicting_model"`
	State            string `json:"state"`
}
type HistoryAPI struct {
	Query      func(context.Context, HistoryQuery) (HistoryPage, error)
	Detail     func(context.Context, string) (HistoryDetail, error)
	Rejections func(context.Context) (HistoryRejections, error)
}

func WithHistory(h http.Handler, api HistoryAPI) http.Handler { h.(*Handler).history = &api; return h }
func isHistoryPath(raw string) bool {
	return raw == HistoryQueryPath || raw == HistoryRejectionsPath || historyDetailPath.MatchString(raw)
}
func (h *Handler) serveHistory(w http.ResponseWriter, r *http.Request) {
	if h.history == nil {
		h.writeError(w, 404, "history_unsupported")
		return
	}
	var result any
	var err error
	bound := MaxHistoryDetailBytes
	switch r.RequestURI {
	case HistoryQueryPath:
		if h.history.Query == nil {
			h.writeError(w, 404, "history_unsupported")
			return
		}
		raw, e := io.ReadAll(io.LimitReader(r.Body, (8<<10)+1))
		if e != nil {
			h.writeError(w, 400, "invalid_request")
			return
		}
		if len(raw) > 8<<10 {
			h.writeError(w, 413, "request_too_large")
			return
		}
		var q HistoryQuery
		if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil || configShape(raw, reflect.TypeFor[HistoryQuery](), "") != nil || json.Unmarshal(raw, &q) != nil {
			h.writeError(w, 400, "invalid_request")
			return
		}
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &fields)
		_, hasLimit := fields["limit"]
		if hasLimit && q.Limit < 1 || q.Limit > 100 || len(q.Cursor) > 2048 {
			h.writeError(w, 400, "invalid_request")
			return
		}
		result, err = h.history.Query(r.Context(), q)
		bound = MaxHistoryPageBytes
	case HistoryRejectionsPath:
		if h.history.Rejections == nil {
			h.writeError(w, 404, "history_unsupported")
			return
		}
		if r.ContentLength != 0 {
			h.writeError(w, 400, "invalid_request")
			return
		}
		rejections, rejectionErr := h.history.Rejections(r.Context())
		if rejectionErr == nil && !validHistoryRejections(rejections) {
			h.writeError(w, 503, "history_unavailable")
			return
		}
		result, err = rejections, rejectionErr
		bound = MaxHistoryRejectionsBytes
	default:
		if h.history.Detail == nil {
			h.writeError(w, 404, "history_unsupported")
			return
		}
		if r.ContentLength != 0 {
			h.writeError(w, 400, "invalid_request")
			return
		}
		id := historyDetailPath.FindStringSubmatch(r.RequestURI)[1]
		detail, detailErr := h.history.Detail(r.Context(), id)
		if detailErr == nil && (len(detail.Attempts) > routepolicy.MaxRecordedAttempts || len(detail.Skips) > store.MaxFailoverSkips || !validHistoryDiagnostics(detail.Diagnostics)) {
			h.writeError(w, 503, "history_unavailable")
			return
		}
		result, err = detail, detailErr
	}
	if err != nil {
		var e *ConfigError
		if errors.As(err, &e) {
			h.writeConfigError(w, e)
		} else {
			h.writeError(w, 503, "history_unavailable")
		}
		return
	}
	blob, e := json.Marshal(result)
	if e != nil || len(blob) > bound {
		h.writeError(w, 503, "history_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(blob)
}

// validHistoryDiagnostics refuses any sidecar that could escape the published
// contract. The empty object is valid, but a present object must carry a state
// and a records array; records are unique attempts 0..4 with closed enums.
func validHistoryDiagnostics(d *HistoryDiagnostics) bool {
	if d == nil {
		return true
	}
	if !oneOf(d.State, "available", "partial", "unavailable") || d.Records == nil || len(d.Records) > MaxHistoryDiagnosticRecords {
		return false
	}
	seen := make([]bool, MaxHistoryDiagnosticRecords)
	for _, record := range d.Records {
		if record.AttemptNo < 0 || record.AttemptNo > MaxHistoryDiagnosticRecords-1 || seen[record.AttemptNo] {
			return false
		}
		seen[record.AttemptNo] = true
		if !validHistoryDiagnosticRecord(record) {
			return false
		}
	}
	return true
}

func validHistoryDiagnosticRecord(record HistoryDiagnostic) bool {
	if !oneOf(record.Stage, "prehistory", "privacy_prepare", "dispatch", "response", "stream", "recovery") ||
		!oneOf(record.Reason, "unknown", "privacy_prepare", "privacy_policy_unavailable",
			"privacy_service_not_ready", "privacy_repository_unavailable",
			"privacy_detector_unavailable", "upstream_stream", "tool_identity_id_conflict",
			"dns", "connect", "tls", "timeout", "http", "stream", "cancel", "recovery") ||
		!oneOf(record.Source, "router", "upstream") {
		return false
	}
	return record.ObservedAtMS >= 0 && record.ObservedAtMS <= maxHistoryObservedMS &&
		validHistoryHTTP(record.UpstreamHTTP) && validHistoryHTTP(record.DownstreamHTTP)
}

func validHistoryHTTP(status *int) bool {
	return status == nil || *status >= 100 && *status <= 599
}

func validHistoryRejections(all HistoryRejections) bool {
	if all.AsOf == "" || len(all.AsOf) > 35 || all.Items == nil || len(all.Items) > MaxHistoryRejectionItems {
		return false
	}
	for _, item := range all.Items {
		if !historyDiagnosticID.MatchString(item.DiagnosticID) || item.Stage != "prehistory" || item.Source != "router" {
			return false
		}
		if !validHistoryDiagnosticRecord(HistoryDiagnostic{AttemptNo: 0, Stage: item.Stage, Reason: item.Reason, Source: item.Source, ObservedAtMS: item.ObservedAtMS, UpstreamHTTP: item.UpstreamHTTP, DownstreamHTTP: item.DownstreamHTTP}) {
			return false
		}
	}
	return true
}
