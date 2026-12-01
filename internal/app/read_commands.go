package app

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"sluice/internal/control"
	"sluice/internal/health"
	"sluice/internal/privacy"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

const (
	requestsDefaultLimit = 20
	requestsMaxLimit     = 200
	// The server caps one history page at 100 rows and the CLI caps the list at
	// 200. A fixed page budget still bounds a client-side session/status scan.
	requestsMaxPages = 10
	requestsPageSize = 100
	maxBriefBytes    = 4 << 10
	localTimeLayout  = "2006-01-02 15:04:05 -07:00"
	requestLogTail   = 500
)

var readRequestID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var decimalString = regexp.MustCompile(`^[0-9]+$`)

// parseHistoryBound accepts a relative duration, a local clock time, or an
// RFC3339 instant. A clock time later than now belongs to the previous day so
// an agent can ask for a window that crosses midnight without spelling a date.
func parseHistoryBound(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, errors.New("empty time")
	}
	if duration, err := time.ParseDuration(raw); err == nil {
		if duration <= 0 {
			return time.Time{}, errors.New("duration must be positive")
		}
		return now.Add(-duration), nil
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed, nil
	}
	for _, layout := range []string{"15:04:05", "15:04"} {
		clock, err := time.ParseInLocation(layout, raw, now.Location())
		if err != nil {
			continue
		}
		candidate := time.Date(now.Year(), now.Month(), now.Day(), clock.Hour(), clock.Minute(), clock.Second(), 0, now.Location())
		if candidate.After(now) {
			candidate = candidate.AddDate(0, 0, -1)
		}
		return candidate, nil
	}
	return time.Time{}, errors.New("expected a duration, HH:MM[:SS], or RFC3339 time")
}

// redactedValue replaces a credential or an ambiguous diagnostic.
const redactedValue = "[redacted]"

var freeTextPlaceholders = regexp.MustCompile(placeholderCredentialKey)

const placeholderCredentialKey = `\{\{(?:SECRET|API_KEY|PASSWORD|TOKEN|ACCESS_TOKEN|REFRESH_TOKEN|CLIENT_SECRET|PRIVATE_KEY)_[A-Za-z0-9_]+\}\}`
const credentialKeyPattern = `x(?:[-_ ]?goog)?[-_ ]?api[-_ ]?key|x[-_ ]?auth[-_ ]?token|api[-_ ]?key|access[-_ ]?token|refresh[-_ ]?token|auth[-_ ]?token|client[-_ ]?secret|private[-_ ]?key|set[-_ ]?cookie|cookie|secret[-_ ]?key|secret|` + placeholderCredentialKey + `|password|passwd|passphrase|token|credential|key|proxy[-_ ]?authorization|authorization|auth`
const credentialKeyQuote = `\\*["']?`

// Match only the assignment prefix (including bare or escaped quoted keys).
// Capture the leading boundary so it survives removal of the entire field.
var credentialAssignment = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_-])` + credentialKeyQuote + `(?:` + credentialKeyPattern + `)` + credentialKeyQuote + `\s*[:=]\s*`)

// ponytail: Only a single token or closed quoted scalar at end of text has a
// trusted boundary here. Suppress other shapes rather than parsing mixed formats.
var singleCredentialValue = regexp.MustCompile(`^(?:[A-Za-z0-9._~+/=-]+|"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')$`)

var bearerCredential = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]{4,}`)

// Other authentication schemes carry an opaque credential without an
// Authorization assignment. Require a token-shaped value so ordinary prose
// such as "token budget" stays readable.
var otherAuthCredential = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_-])(?:token|apikey|api[-_ ]?key|x[-_ ]?auth[-_ ]?token)\s+(?:[A-Za-z0-9._~+/=-]{8,}|"[^"\r\n]{4,}"|'[^'\r\n]{4,}')`)

// Digest authentication carries several quoted fields, not one token. The
// whole remainder is replaced because a partial field match would leave the
// other quoted credentials behind.
var digestCredential = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_-])digest\s+[^\r\n]*`)

var prefixedCredential = regexp.MustCompile(`(?i)\b(?:sk|pk|ak|rk)-[A-Za-z0-9_-]{8,}\b|\bgh[pousr]_[A-Za-z0-9]{20,}\b|\bxox[baprs]-[A-Za-z0-9-]{10,}\b|\bAIza[0-9A-Za-z_-]{30,}\b`)

var urlUserInfo = regexp.MustCompile(`\b([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@]+)@`)

func redactFreeText(text string) string {
	// Assignment boundaries have already been checked on the original quotes.
	out := strings.ReplaceAll(text, `\"`, `"`)
	out = freeTextPlaceholders.ReplaceAllString(out, redactedValue)
	out = bearerCredential.ReplaceAllString(out, redactedValue)
	out = otherAuthCredential.ReplaceAllString(out, "${1}"+redactedValue)
	out = digestCredential.ReplaceAllString(out, "${1}"+redactedValue)
	out = prefixedCredential.ReplaceAllString(out, redactedValue)
	return urlUserInfo.ReplaceAllString(out, "${1}"+redactedValue+"@")
}

// Suppress free text if a credential shape survived the redaction passes.
func freeTextLeaks(text string) bool {
	for _, pattern := range []*regexp.Regexp{credentialAssignment, freeTextPlaceholders, bearerCredential, otherAuthCredential, digestCredential, prefixedCredential} {
		if pattern.MatchString(text) {
			return true
		}
	}
	for _, match := range urlUserInfo.FindAllStringSubmatch(text, -1) {
		if len(match) < 3 || match[2] != redactedValue {
			return true
		}
	}
	return false
}

func flattenFreeText(raw string) string {
	return sanitizeDisplay(strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(raw))
}

func truncateFreeText(out string, max int) string {
	out = strings.TrimSpace(out)
	if max > 0 && len(out) > max {
		out = out[:max]
		for len(out) > 0 && !utf8.ValidString(out) {
			out = out[:len(out)-1]
		}
		out = strings.TrimSpace(out)
	}
	return out
}

// safeFreeTextChecked flattens one untrusted line and removes credential-shaped
// values. ok is false when the line still looks ambiguous; callers that emit
// whole log lines must skip it, while a single diagnostic field may fall back
// to the fixed marker through safeFreeText.
func safeFreeTextChecked(raw string, max int) (string, bool) {
	out := flattenFreeText(raw)
	if span := credentialAssignment.FindStringSubmatchIndex(out); span != nil {
		// Boundary checks must precede replacements: a marker before the first
		// comma says nothing about the remaining array or header values.
		if !singleCredentialValue.MatchString(strings.TrimSpace(out[span[1]:])) {
			return "", false
		}
		out = out[:span[3]] + redactedValue // Keep the leading boundary, not the key.
	}
	out = redactFreeText(out)
	if freeTextLeaks(out) {
		return "", false
	}
	return truncateFreeText(out, max), true
}

// safeFreeText flattens one untrusted line and removes credential-shaped
// values before it reaches any terminal or JSON output.
func safeFreeText(raw string, max int) string {
	out, ok := safeFreeTextChecked(raw, max)
	if !ok {
		return redactedValue
	}
	return out
}

func isRequestIDByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

// containsStandaloneRequestID rejects a substring match inside a longer hash so
// an unrelated log line is not "projected" merely because it shares 32 bytes.
func containsStandaloneRequestID(line, id string) bool {
	for offset := 0; offset < len(line); {
		index := strings.Index(line[offset:], id)
		if index < 0 {
			return false
		}
		start := offset + index
		end := start + len(id)
		if (start == 0 || !isRequestIDByte(line[start-1])) && (end == len(line) || !isRequestIDByte(line[end])) {
			return true
		}
		offset = start + 1
	}
	return false
}

func formatLocalTime(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "未知"
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		if fallback := safeFreeText(raw, 64); fallback != "" {
			return fallback
		}
		return "未知"
	}
	return parsed.In(time.Local).Format(localTimeLayout)
}

func formatLocalMillis(ms int64) string {
	return time.UnixMilli(ms).In(time.Local).Format(localTimeLayout)
}

func formatLocalMillisPtr(ms *int64) *string {
	if ms == nil {
		return nil
	}
	value := formatLocalMillis(*ms)
	return &value
}

func localTimePtr(raw *string) *string {
	if raw == nil {
		return nil
	}
	value := formatLocalTime(*raw)
	return &value
}

func displayOptionalInt(value *int) string {
	if value == nil {
		return "未知"
	}
	return fmt.Sprint(*value)
}

func displayOptionalInt64(value *int64) string {
	if value == nil {
		return "未知"
	}
	return fmt.Sprint(*value)
}

func displayOptionalString(value *string) string {
	if value == nil || *value == "" {
		return "未知"
	}
	return *value
}

func sanitizedStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	cleaned := sanitizeDisplay(*value)
	return &cleaned
}

// numericStringPtr keeps only a non-negative decimal string from the wire.
func numericStringPtr(value *string) *string {
	if value == nil || !decimalString.MatchString(*value) {
		return nil
	}
	cleaned := sanitizeDisplay(*value)
	return &cleaned
}

// requestSummary is the deliberate history-list allowlist. It never carries
// session hashes, upstream model names or free-form error text.
type requestSummary struct {
	StartedAt     string  `json:"started_at"`
	RequestID     string  `json:"request_id"`
	Endpoint      string  `json:"endpoint"`
	Provider      string  `json:"provider"`
	Attempts      int64   `json:"attempts"`
	Status        string  `json:"status"`
	UpstreamHTTP  *int64  `json:"upstream_http"`
	ErrorCode     *string `json:"error_code"`
	FailoverState string  `json:"failover_state"`
}

type requestsCoverage struct {
	RetentionDays int  `json:"retention_days"`
	Live          bool `json:"live"`
}

type requestsView struct {
	Items      []requestSummary `json:"items"`
	Incomplete bool             `json:"incomplete"`
	Coverage   requestsCoverage `json:"coverage"`
}

func requestEffectiveProvider(item control.RoutingRequest) string {
	if item.EffectiveProvider != nil && *item.EffectiveProvider != "" {
		return sanitizeDisplay(*item.EffectiveProvider)
	}
	return sanitizeDisplay(item.Provider)
}

func summarizeRequest(item control.RoutingRequest) requestSummary {
	return requestSummary{
		StartedAt:     formatLocalTime(item.StartedAt),
		RequestID:     sanitizeDisplay(item.RequestID),
		Endpoint:      sanitizeDisplay(item.Endpoint),
		Provider:      requestEffectiveProvider(item),
		Attempts:      item.AttemptCount,
		Status:        sanitizeDisplay(item.Status),
		UpstreamHTTP:  jsSafeIntPtr(item.UpstreamStatus),
		ErrorCode:     sanitizedStringPtr(item.ErrorCode),
		FailoverState: sanitizeDisplay(item.FailoverState),
	}
}

// checkControlRelease proves the running Core belongs to this CLI release
// before a history or configuration read. It reuses the snapshot decoder's
// exact compatibility rules, including the development-build bypass.
func (e cliEnv) checkControlRelease(auth controlAuth) error {
	_, err := e.readSnapshotWithAuth(auth)
	return err
}

func (e cliEnv) runRequests(args []string) int {
	fs := flag.NewFlagSet("requests", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	failed := fs.Bool("failed", false, "only failed requests")
	sinceText := fs.String("since", "", "lower time bound")
	untilText := fs.String("until", "", "upper time bound")
	endpoint := fs.String("endpoint", "", "endpoint filter")
	provider := fs.String("provider", "", "provider filter")
	errorText := fs.String("error", "", "error code filter")
	status := fs.Int("status", 0, "upstream HTTP status filter")
	session := fs.String("session", "", "logical client session filter")
	limit := fs.Int("limit", requestsDefaultLimit, "maximum rows")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(e.stderr, "usage: sluice requests [--failed] [--since TIME] [--until TIME] [--endpoint ID] [--provider ID] [--error CODE] [--status N] [--session ses_...] [--limit N] [--json]")
		return ExitInput
	}
	statusSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "status" {
			statusSet = true
		}
	})
	if *limit < 1 || *limit > requestsMaxLimit {
		return e.fail(ExitInput, fmt.Sprintf("limit must be between 1 and %d", requestsMaxLimit))
	}
	if statusSet && (*status < 100 || *status > 599) {
		return e.fail(ExitInput, "status must be an HTTP status from 100 through 599")
	}
	if *endpoint != "" && !selectionID(*endpoint) {
		return e.fail(ExitInput, "endpoint must be a valid identifier")
	}
	if *provider != "" && !selectionID(*provider) {
		return e.fail(ExitInput, "provider must be a valid identifier")
	}
	if *errorText != "" && !errorCodePattern.MatchString(*errorText) {
		return e.fail(ExitInput, "error code must contain only lowercase letters, digits and underscores")
	}

	now := time.Now()
	to := now
	if *untilText != "" {
		parsed, err := parseHistoryBound(*untilText, now)
		if err != nil {
			return e.fail(ExitInput, "invalid --until time")
		}
		to = parsed
	}
	from := to.Add(-14 * 24 * time.Hour)
	if *sinceText != "" {
		parsed, err := parseHistoryBound(*sinceText, now)
		if err != nil {
			return e.fail(ExitInput, "invalid --since time")
		}
		from = parsed
	}
	if !from.Before(to) {
		return e.fail(ExitInput, "since must be before until")
	}
	if to.Sub(from) > 14*24*time.Hour {
		return e.fail(ExitInput, "time window cannot exceed 14 days")
	}
	if to.After(now) {
		return e.fail(ExitInput, "until must not be in the future")
	}

	base := control.HistoryQuery{
		From:      from.UTC().Format(time.RFC3339Nano),
		To:        to.UTC().Format(time.RFC3339Nano),
		Endpoint:  *endpoint,
		Provider:  *provider,
		ErrorCode: *errorText,
	}
	if *failed {
		base.Status = "failed"
	}
	statusFilter := 0
	if statusSet {
		statusFilter = *status
	}

	auth, err := e.controlAuth()
	if err != nil {
		return e.failControlRead(err)
	}
	defer clear(auth.Token)
	if err := e.checkControlRelease(auth); err != nil {
		return e.failControlRead(err)
	}
	items, coverage, incomplete, err := e.queryRequests(auth, base, *limit, *session, statusFilter)
	if err != nil {
		return e.failControlRead(err)
	}
	return e.writeRequests(items, coverage, incomplete, *asJSON)
}

// queryRequests pages through the bounded history API. A server cursor is
// always carried forward; the fixed page budget and the local limit keep a
// filtered scan finite.
func (e cliEnv) queryRequests(auth controlAuth, base control.HistoryQuery, limit int, session string, status int) ([]control.RoutingRequest, control.HistoryCoverage, bool, error) {
	items := make([]control.RoutingRequest, 0, limit)
	var coverage control.HistoryCoverage
	cursor := ""
	incomplete := false
	complete := false
	for page := 0; page < requestsMaxPages; page++ {
		pageLimit := requestsPageSize
		remaining := limit - len(items)
		if remaining < pageLimit {
			pageLimit = remaining
		}
		if pageLimit < 1 {
			complete = true
			break
		}
		query := base
		query.Limit = pageLimit
		query.Cursor = cursor
		body, err := json.Marshal(query)
		if err != nil {
			return nil, coverage, false, &controlReadError{ExitCode: ExitUnavailable, Code: "control_response_invalid"}
		}
		raw, err := e.callControl(e.ctx, auth, controlRequest{
			Method: http.MethodPost,
			Path:   control.HistoryQueryPath,
			Body:   body,
			Limit:  control.MaxHistoryPageBytes,
		})
		if err != nil {
			return nil, coverage, false, err
		}
		var result control.HistoryPage
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, coverage, false, &controlReadError{ExitCode: ExitUnavailable, Code: "control_response_invalid"}
		}
		coverage = result.Coverage
		for _, item := range result.Items {
			if session != "" && (item.ClientSession == nil || item.ClientSession.ID != session) {
				continue
			}
			if status != 0 && (item.UpstreamStatus == nil || int(*item.UpstreamStatus) != status) {
				continue
			}
			items = append(items, item)
			if len(items) >= limit {
				break
			}
		}
		if len(items) >= limit {
			incomplete = result.NextCursor != nil
			complete = true
			break
		}
		if result.NextCursor == nil {
			complete = true
			break
		}
		cursor = *result.NextCursor
	}
	if !complete {
		incomplete = true
	}
	return items, coverage, incomplete, nil
}

func (e cliEnv) writeRequests(items []control.RoutingRequest, coverage control.HistoryCoverage, incomplete bool, asJSON bool) int {
	summaries := make([]requestSummary, 0, len(items))
	for _, item := range items {
		summaries = append(summaries, summarizeRequest(item))
	}
	if asJSON {
		blob, err := json.MarshalIndent(requestsView{
			Items:      summaries,
			Incomplete: incomplete,
			Coverage:   requestsCoverage{RetentionDays: coverage.RetentionDays, Live: coverage.Live},
		}, "", "  ")
		if err != nil {
			return e.fail(ExitUnavailable, "the request list could not be encoded")
		}
		fmt.Fprintln(e.stdout, string(blob))
		return ExitSuccess
	}
	if len(summaries) == 0 {
		fmt.Fprintln(e.stdout, "没有匹配的请求")
	}
	for _, item := range summaries {
		fmt.Fprintf(e.stdout, "%s %s endpoint=%s provider=%s attempts=%d status=%s upstream_http=%s error=%s failover=%s\n",
			item.StartedAt, item.RequestID, item.Endpoint, item.Provider, item.Attempts, item.Status,
			displayOptionalInt64(item.UpstreamHTTP), displayOptionalString(item.ErrorCode), item.FailoverState)
	}
	if incomplete {
		fmt.Fprintln(e.stdout, "结果不全: 已达到固定翻页上限或列表上限，请缩小时间窗或增加过滤条件")
	}
	return ExitSuccess
}

type requestHeadView struct {
	RequestID           string  `json:"request_id"`
	Endpoint            string  `json:"endpoint"`
	Provider            string  `json:"provider"`
	Model               string  `json:"model,omitempty"`
	Decision            string  `json:"decision,omitempty"`
	SelectionGeneration string  `json:"selection_generation,omitempty"`
	StartedAt           string  `json:"started_at,omitempty"`
	FinishedAt          *string `json:"finished_at,omitempty"`
	Status              string  `json:"status,omitempty"`
	Attempts            int64   `json:"attempts,omitempty"`
	UpstreamHTTP        *int64  `json:"upstream_http,omitempty"`
	DurationMS          *int64  `json:"duration_ms,omitempty"`
	TTFTMS              *int64  `json:"ttft_ms,omitempty"`
	ErrorCode           *string `json:"error_code,omitempty"`
	FailoverState       string  `json:"failover_state,omitempty"`
}

type decisionConditionView struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	Matched bool   `json:"matched"`
}

type decisionView struct {
	State               string                  `json:"state"`
	Source              string                  `json:"source,omitempty"`
	AdmittedProvider    string                  `json:"admitted_provider,omitempty"`
	SelectedProvider    string                  `json:"selected_provider,omitempty"`
	DesiredProvider     *string                 `json:"desired_provider,omitempty"`
	GroupState          *string                 `json:"group_state,omitempty"`
	BindingProvider     *string                 `json:"binding_provider,omitempty"`
	BindingModel        *string                 `json:"binding_model,omitempty"`
	CacheTTLSeconds     *int64                  `json:"cache_ttl_seconds,omitempty"`
	BindingLastActivity *string                 `json:"binding_last_activity,omitempty"`
	EvaluatedAt         *string                 `json:"evaluated_at,omitempty"`
	Generation          int64                   `json:"generation,omitempty"`
	Group               *string                 `json:"group,omitempty"`
	Rule                *string                 `json:"rule,omitempty"`
	Conditions          []decisionConditionView `json:"conditions,omitempty"`
}

type allocationStepView struct {
	Kind  string `json:"kind"`
	ID    string `json:"id,omitempty"`
	Index int    `json:"index"`
}

type allocationNodeView struct {
	NodeKey         string `json:"node_key"`
	GroupID         string `json:"group_id"`
	MemberKind      string `json:"member_kind"`
	MemberID        string `json:"member_id"`
	RuleEpoch       string `json:"rule_epoch"`
	BindingRevision string `json:"binding_revision"`
}

type allocationPathView struct {
	Source []allocationStepView `json:"source"`
	Nodes  []allocationNodeView `json:"nodes"`
}

type allocationAttemptView struct {
	Number int64               `json:"number"`
	Scope  string              `json:"scope"`
	Path   *allocationPathView `json:"path"`
}

type allocationWaitView struct {
	Attempt   int64   `json:"attempt"`
	Kind      string  `json:"kind"`
	ElapsedMS *string `json:"elapsed_ms"`
}

type allocationView struct {
	State      string                  `json:"state"`
	Scope      string                  `json:"scope"`
	Reason     string                  `json:"reason"`
	Revision   string                  `json:"revision,omitempty"`
	Generation string                  `json:"generation,omitempty"`
	Path       *allocationPathView     `json:"path"`
	Attempts   []allocationAttemptView `json:"attempts"`
	Waits      []allocationWaitView    `json:"waits"`
}

type attemptTokensView struct {
	Prompt    *int64 `json:"prompt"`
	Cached    *int64 `json:"cached"`
	Output    *int64 `json:"output"`
	Reasoning *int64 `json:"reasoning,omitempty"`
}

type attemptView struct {
	Number                 int64              `json:"number"`
	Provider               string             `json:"provider,omitempty"`
	Model                  string             `json:"model,omitempty"`
	UpstreamModel          string             `json:"upstream_model,omitempty"`
	Reason                 string             `json:"reason,omitempty"`
	StartedAt              string             `json:"started_at,omitempty"`
	FinishedAt             *string            `json:"finished_at,omitempty"`
	ElapsedMS              *int64             `json:"elapsed_ms,omitempty"`
	TTFTMS                 *int64             `json:"ttft_ms,omitempty"`
	UpstreamHTTP           *int64             `json:"upstream_http,omitempty"`
	Status                 string             `json:"status,omitempty"`
	ErrorCode              *string            `json:"error_code,omitempty"`
	CommitState            string             `json:"commit_state,omitempty"`
	DispatchStarted        *bool              `json:"dispatch_started,omitempty"`
	FirstTextAt            *string            `json:"first_text_at,omitempty"`
	GenerationMS           *int64             `json:"generation_ms,omitempty"`
	Tokens                 *attemptTokensView `json:"tokens,omitempty"`
	UpstreamError          *string            `json:"upstream_error,omitempty"`
	UpstreamErrorTruncated bool               `json:"upstream_error_truncated,omitempty"`
}

type skipView struct {
	Provider string  `json:"provider"`
	Model    string  `json:"model,omitempty"`
	Reason   string  `json:"reason"`
	RetryAt  *string `json:"retry_at,omitempty"`
}

type usageView struct {
	Known  bool   `json:"known"`
	Prompt *int64 `json:"prompt"`
	Cached *int64 `json:"cached"`
	Output *int64 `json:"output"`
}

type responseModelView struct {
	ReturnedModel    string `json:"returned_model,omitempty"`
	ConflictingModel string `json:"conflicting_model,omitempty"`
	State            string `json:"state,omitempty"`
}

type diagnosticView struct {
	Attempt             int    `json:"attempt"`
	Stage               string `json:"stage"`
	Reason              string `json:"reason"`
	Source              string `json:"source"`
	ObservedAt          string `json:"observed_at"`
	UpstreamHTTP        *int   `json:"upstream_http,omitempty"`
	DownstreamHTTP      *int   `json:"downstream_http,omitempty"`
	DispatchStarted     *bool  `json:"dispatch_started,omitempty"`
	DownstreamCommitted *bool  `json:"downstream_committed,omitempty"`
}

type diagnosticsView struct {
	State   string           `json:"state"`
	Records []diagnosticView `json:"records"`
}

type requestDetailView struct {
	Request         requestHeadView    `json:"request"`
	Decision        decisionView       `json:"decision"`
	Allocation      *allocationView    `json:"allocation,omitempty"`
	Attempts        []attemptView      `json:"attempts"`
	Skips           []skipView         `json:"skips,omitempty"`
	Usage           *usageView         `json:"usage,omitempty"`
	DispatchStarted *bool              `json:"dispatch_started,omitempty"`
	ResponseModel   *responseModelView `json:"response_model,omitempty"`
	Diagnostics     *diagnosticsView   `json:"diagnostics,omitempty"`
	Masking         *maskingReuseView  `json:"masking,omitempty"`
	Logs            []string           `json:"logs,omitempty"`
	LogNote         string             `json:"log_note,omitempty"`
}

// maskingReuseView is the only masking-journal fact request detail consumes:
// how many texts reused another detector's result and that detector's fixed
// identity. It never carries a body, value or position.
type maskingReuseView struct {
	ReusedTexts         int                   `json:"reused_texts"`
	ReusedModelArtifact privacy.ModelIdentity `json:"reused_model_artifact"`
}

func buildAllocationPath(path *control.AllocationPathWire) *allocationPathView {
	if path == nil {
		return nil
	}
	view := &allocationPathView{
		Source: make([]allocationStepView, 0, len(path.Source)),
		Nodes:  make([]allocationNodeView, 0, len(path.Nodes)),
	}
	for _, step := range path.Source {
		view.Source = append(view.Source, allocationStepView{
			Kind:  sanitizeDisplay(step.Kind),
			ID:    sanitizeDisplay(step.ID),
			Index: step.Index,
		})
	}
	for _, node := range path.Nodes {
		view.Nodes = append(view.Nodes, allocationNodeView{
			NodeKey:         sanitizeDisplay(node.NodeKey),
			GroupID:         sanitizeDisplay(node.GroupID),
			MemberKind:      sanitizeDisplay(node.Member.Kind),
			MemberID:        sanitizeDisplay(node.Member.ID),
			RuleEpoch:       sanitizeDisplay(node.RuleEpoch),
			BindingRevision: sanitizeDisplay(node.BindingRevision),
		})
	}
	return view
}

func buildAllocationView(observation *control.AllocationObservation) *allocationView {
	if observation == nil {
		return nil
	}
	view := &allocationView{
		State:      sanitizeDisplay(observation.State),
		Scope:      sanitizeDisplay(observation.Scope),
		Reason:     sanitizeDisplay(observation.Reason),
		Revision:   sanitizeDisplay(observation.Revision),
		Generation: sanitizeDisplay(observation.Generation),
		Path:       buildAllocationPath(observation.Path),
		Attempts:   make([]allocationAttemptView, 0, len(observation.Attempts)),
		Waits:      make([]allocationWaitView, 0, len(observation.Waits)),
	}
	for _, attempt := range observation.Attempts {
		view.Attempts = append(view.Attempts, allocationAttemptView{
			Number: attempt.Number,
			Scope:  sanitizeDisplay(attempt.Scope),
			Path:   buildAllocationPath(attempt.Path),
		})
	}
	for _, wait := range observation.Waits {
		view.Waits = append(view.Waits, allocationWaitView{
			Attempt:   wait.Attempt,
			Kind:      sanitizeDisplay(wait.Kind),
			ElapsedMS: sanitizedStringPtr(wait.ElapsedMS),
		})
	}
	return view
}

func attemptElapsedMS(attempt control.HistoryAttempt) *int64 {
	if attempt.FinishedAtMS == nil || *attempt.FinishedAtMS < attempt.StartedAtMS {
		return nil
	}
	return jsSafeInt(*attempt.FinishedAtMS - attempt.StartedAtMS)
}

func buildRequestDetailView(detail control.HistoryDetail) requestDetailView {
	request := detail.Request
	view := requestDetailView{
		Request: requestHeadView{
			RequestID:           sanitizeDisplay(request.RequestID),
			Endpoint:            sanitizeDisplay(request.Endpoint),
			Provider:            requestEffectiveProvider(request),
			Model:               sanitizeDisplay(request.Model),
			Decision:            sanitizeDisplay(request.Decision),
			SelectionGeneration: sanitizeDisplay(request.SelectionGeneration),
			StartedAt:           formatLocalTime(request.StartedAt),
			FinishedAt:          localTimePtr(request.FinishedAt),
			Status:              sanitizeDisplay(request.Status),
			Attempts:            request.AttemptCount,
			UpstreamHTTP:        jsSafeIntPtr(request.UpstreamStatus),
			DurationMS:          jsSafeIntPtr(request.DurationMS),
			TTFTMS:              jsSafeIntPtr(request.TTFTMS),
			ErrorCode:           sanitizedStringPtr(request.ErrorCode),
			FailoverState:       sanitizeDisplay(request.FailoverState),
		},
		Decision: decisionView{
			State:               sanitizeDisplay(detail.Decision.State),
			Source:              sanitizeDisplay(detail.Decision.Source),
			AdmittedProvider:    sanitizeDisplay(detail.Decision.AdmittedProvider),
			SelectedProvider:    sanitizeDisplay(detail.Decision.SelectedProvider),
			DesiredProvider:     sanitizedStringPtr(detail.Decision.DesiredProvider),
			GroupState:          sanitizedStringPtr(detail.Decision.GroupState),
			BindingProvider:     sanitizedStringPtr(detail.Decision.BindingProvider),
			BindingModel:        sanitizedStringPtr(detail.Decision.BindingModel),
			CacheTTLSeconds:     jsSafeIntPtr(detail.Decision.CacheTTLSeconds),
			BindingLastActivity: formatLocalMillisPtr(detail.Decision.BindingLastActivityMS),
			EvaluatedAt:         formatLocalMillisPtr(detail.Decision.EvaluatedAtMS),
			Generation:          detail.Decision.SelectedGeneration,
			Group:               sanitizedStringPtr(detail.Decision.GroupID),
			Rule:                sanitizedStringPtr(detail.Decision.RuleID),
			Conditions:          make([]decisionConditionView, 0, len(detail.Decision.Conditions)),
		},
		Allocation:      buildAllocationView(request.Allocation),
		Attempts:        make([]attemptView, 0, len(detail.Attempts)),
		Skips:           make([]skipView, 0, len(detail.Skips)),
		DispatchStarted: detail.DispatchStarted,
	}
	for _, condition := range detail.Decision.Conditions {
		view.Decision.Conditions = append(view.Decision.Conditions, decisionConditionView{
			Path:    sanitizeDisplay(condition.Path),
			Kind:    sanitizeDisplay(condition.Kind),
			Matched: condition.Matched,
		})
	}
	for _, attempt := range detail.Attempts {
		item := attemptView{
			Number:          attempt.Number,
			Provider:        sanitizeDisplay(attempt.Provider),
			Model:           sanitizeDisplay(attempt.Model),
			UpstreamModel:   sanitizeDisplay(attempt.UpstreamModel),
			Reason:          sanitizeDisplay(attempt.Reason),
			StartedAt:       formatLocalMillis(attempt.StartedAtMS),
			FinishedAt:      formatLocalMillisPtr(attempt.FinishedAtMS),
			ElapsedMS:       attemptElapsedMS(attempt),
			TTFTMS:          jsSafeIntPtr(attempt.TTFTMS),
			UpstreamHTTP:    jsSafeIntPtr(attempt.UpstreamStatus),
			Status:          sanitizeDisplay(attempt.Status),
			ErrorCode:       sanitizedStringPtr(attempt.ErrorCode),
			CommitState:     sanitizeDisplay(attempt.CommitState),
			DispatchStarted: attempt.DispatchStarted,
			FirstTextAt:     formatLocalMillisPtr(attempt.FirstTextAtMS),
			GenerationMS:    jsSafeIntPtr(attempt.AnswerGenerationMS),
		}
		if attempt.PromptTokens != nil || attempt.CachedTokens != nil || attempt.OutputTokens != nil || attempt.ReasoningTokens != nil {
			item.Tokens = &attemptTokensView{
				Prompt:    jsSafeIntPtr(attempt.PromptTokens),
				Cached:    jsSafeIntPtr(attempt.CachedTokens),
				Output:    jsSafeIntPtr(attempt.OutputTokens),
				Reasoning: jsSafeIntPtr(attempt.ReasoningTokens),
			}
		}
		if attempt.UpstreamError != nil {
			message := safeFreeText(attempt.UpstreamError.Message, 4096)
			item.UpstreamError = &message
			item.UpstreamErrorTruncated = attempt.UpstreamError.Truncated
		}
		view.Attempts = append(view.Attempts, item)
	}
	for _, skip := range detail.Skips {
		view.Skips = append(view.Skips, skipView{
			Provider: sanitizeDisplay(skip.Provider),
			Model:    sanitizeDisplay(skip.Model),
			Reason:   sanitizeDisplay(skip.Reason),
			RetryAt:  formatLocalMillisPtr(skip.RetryAtMS),
		})
	}
	if detail.AttemptUsage != nil {
		view.Usage = &usageView{
			Known:  detail.AttemptUsage.Known,
			Prompt: jsSafeIntPtr(detail.AttemptUsage.PromptTokens),
			Cached: jsSafeIntPtr(detail.AttemptUsage.CachedTokens),
			Output: jsSafeIntPtr(detail.AttemptUsage.OutputTokens),
		}
	}
	if detail.ResponseModel != nil {
		view.ResponseModel = &responseModelView{
			ReturnedModel:    sanitizeDisplay(detail.ResponseModel.ReturnedModel),
			ConflictingModel: sanitizeDisplay(detail.ResponseModel.ConflictingModel),
			State:            sanitizeDisplay(detail.ResponseModel.State),
		}
	}
	if detail.Diagnostics != nil {
		diagnostics := &diagnosticsView{
			State:   sanitizeDisplay(detail.Diagnostics.State),
			Records: make([]diagnosticView, 0, len(detail.Diagnostics.Records)),
		}
		for _, record := range detail.Diagnostics.Records {
			diagnostics.Records = append(diagnostics.Records, diagnosticView{
				Attempt:             record.AttemptNo,
				Stage:               sanitizeDisplay(record.Stage),
				Reason:              sanitizeDisplay(record.Reason),
				Source:              sanitizeDisplay(record.Source),
				ObservedAt:          formatLocalMillis(record.ObservedAtMS),
				UpstreamHTTP:        record.UpstreamHTTP,
				DownstreamHTTP:      record.DownstreamHTTP,
				DispatchStarted:     record.DispatchStarted,
				DownstreamCommitted: record.DownstreamCommitted,
			})
		}
		view.Diagnostics = diagnostics
	}
	return view
}

func (e cliEnv) runRequest(args []string) int {
	var id string
	withLog := false
	asJSON := false
	for _, arg := range args {
		switch {
		case arg == "--log":
			withLog = true
		case arg == "--json":
			asJSON = true
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintln(e.stderr, "usage: sluice request <REQUEST_ID> [--log] [--json]")
			return ExitInput
		case id == "":
			id = arg
		default:
			fmt.Fprintln(e.stderr, "usage: sluice request <REQUEST_ID> [--log] [--json]")
			return ExitInput
		}
	}
	if !readRequestID.MatchString(id) {
		return e.fail(ExitInput, "request id must be 32 lowercase hexadecimal characters")
	}

	auth, err := e.controlAuth()
	if err != nil {
		return e.failControlRead(err)
	}
	defer clear(auth.Token)
	if err := e.checkControlRelease(auth); err != nil {
		return e.failControlRead(err)
	}
	raw, err := e.callControl(e.ctx, auth, controlRequest{
		Method: http.MethodGet,
		Path:   "/api/v3/history/requests/" + id,
		Limit:  control.MaxHistoryDetailBytes,
	})
	if err != nil {
		return e.failControlRead(err)
	}
	var detail control.HistoryDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		return e.failControlRead(&controlReadError{ExitCode: ExitUnavailable, Code: "control_response_invalid"})
	}
	view := buildRequestDetailView(detail)
	// The masking journal is best-effort: an absent, evicted or unavailable
	// record never changes the routing detail's success or its exit code. Only
	// the reuse count and the source identity are consumed.
	view.Masking = e.readMaskingReuse(e.ctx, auth, id)
	logNote := ""
	if withLog {
		rawLogs, err := e.callControl(e.ctx, auth, controlRequest{
			Method: http.MethodGet,
			Path:   fmt.Sprintf("/api/v3/core/logs?tail=%d", requestLogTail),
			Limit:  2 << 20,
		})
		if err != nil {
			logNote = "日志不可用: " + controlErrorMessage(err)
		} else {
			var logs control.LogResult
			if err := json.Unmarshal(rawLogs, &logs); err != nil {
				logNote = "日志不可用: control_response_invalid"
			} else if !logs.Available {
				logNote = "日志不可用"
			} else {
				matched, suppressed := 0, 0
				for _, line := range logs.Lines {
					flat := flattenFreeText(line)
					if !containsStandaloneRequestID(flat, id) {
						continue
					}
					matched++
					cleaned, ok := safeFreeTextChecked(flat, 2048)
					if !ok {
						suppressed++
						continue
					}
					if cleaned != "" {
						view.Logs = append(view.Logs, cleaned)
					}
				}
				switch {
				case len(view.Logs) == 0 && suppressed > 0:
					logNote = "匹配的日志行包含无法安全显示的凭据，已省略"
				case len(view.Logs) == 0 && matched > 0:
					logNote = "匹配的日志行没有可显示内容"
				case len(view.Logs) == 0:
					logNote = "没有匹配的日志行"
				}
			}
		}
		view.LogNote = logNote
	}

	if asJSON {
		blob, err := json.MarshalIndent(view, "", "  ")
		if err != nil {
			return e.fail(ExitUnavailable, "the request detail could not be encoded")
		}
		fmt.Fprintln(e.stdout, string(blob))
		return ExitSuccess
	}
	printRequestDetail(e.stdout, view)
	return ExitSuccess
}

// readMaskingReuse fetches the request's masking-journal record best-effort and
// keeps only the additive reuse facts. A missing record, an older Core without
// the fields, an error or a malformed response all yield no view.
func (e cliEnv) readMaskingReuse(ctx context.Context, auth controlAuth, id string) *maskingReuseView {
	raw, err := e.callControl(ctx, auth, controlRequest{
		Method:  http.MethodGet,
		Path:    "/api/v3/privacy/masking/records/" + id,
		Limit:   256 << 10,
		Details: true,
	})
	if err != nil {
		return nil
	}
	var record struct {
		ReusedTexts         int                    `json:"reused_texts"`
		ReusedModelArtifact *privacy.ModelIdentity `json:"reused_model_artifact"`
	}
	if json.Unmarshal(raw, &record) != nil || record.ReusedTexts <= 0 || record.ReusedModelArtifact == nil {
		return nil
	}
	return &maskingReuseView{ReusedTexts: record.ReusedTexts, ReusedModelArtifact: *record.ReusedModelArtifact}
}

func printAllocationPath(out io.Writer, label string, path *allocationPathView) {
	if path == nil {
		fmt.Fprintf(out, "  %s: 无\n", label)
		return
	}
	for _, step := range path.Source {
		fmt.Fprintf(out, "  %s: kind=%s id=%s index=%d\n", label, step.Kind, step.ID, step.Index)
	}
	for _, node := range path.Nodes {
		fmt.Fprintf(out, "  node: key=%s group=%s member=%s/%s rule_epoch=%s binding_revision=%s\n",
			node.NodeKey, node.GroupID, node.MemberKind, node.MemberID, node.RuleEpoch, node.BindingRevision)
	}
}

func printRequestDetail(out io.Writer, view requestDetailView) {
	request := view.Request
	fmt.Fprintf(out, "request: %s started=%s endpoint=%s provider=%s model=%s decision=%s selection_generation=%s status=%s attempts=%d upstream_http=%s duration_ms=%s ttft_ms=%s finished=%s error=%s failover=%s\n",
		request.RequestID, request.StartedAt, request.Endpoint, request.Provider, request.Model, request.Decision, request.SelectionGeneration,
		request.Status, request.Attempts, displayOptionalInt64(request.UpstreamHTTP), displayOptionalInt64(request.DurationMS),
		displayOptionalInt64(request.TTFTMS), displayOptionalString(request.FinishedAt), displayOptionalString(request.ErrorCode), request.FailoverState)
	fmt.Fprintf(out, "decision: state=%s source=%s admitted=%s selected=%s desired=%s group_state=%s binding_provider=%s binding_model=%s cache_ttl=%s binding_last_activity=%s evaluated_at=%s generation=%d group=%s rule=%s\n",
		view.Decision.State, view.Decision.Source, view.Decision.AdmittedProvider, view.Decision.SelectedProvider,
		displayOptionalString(view.Decision.DesiredProvider), displayOptionalString(view.Decision.GroupState),
		displayOptionalString(view.Decision.BindingProvider), displayOptionalString(view.Decision.BindingModel),
		displayOptionalInt64(view.Decision.CacheTTLSeconds), displayOptionalString(view.Decision.BindingLastActivity),
		displayOptionalString(view.Decision.EvaluatedAt),
		view.Decision.Generation, displayOptionalString(view.Decision.Group), displayOptionalString(view.Decision.Rule))
	for _, condition := range view.Decision.Conditions {
		fmt.Fprintf(out, "  condition: path=%s kind=%s matched=%t\n", condition.Path, condition.Kind, condition.Matched)
	}
	if allocation := view.Allocation; allocation != nil {
		fmt.Fprintf(out, "allocation: state=%s scope=%s reason=%s revision=%s generation=%s\n",
			allocation.State, allocation.Scope, allocation.Reason, allocation.Revision, allocation.Generation)
		printAllocationPath(out, "path", allocation.Path)
		for _, attempt := range allocation.Attempts {
			fmt.Fprintf(out, "  allocation_attempt %d: scope=%s\n", attempt.Number, attempt.Scope)
			printAllocationPath(out, fmt.Sprintf("attempt_path %d", attempt.Number), attempt.Path)
		}
		if len(allocation.Waits) == 0 {
			fmt.Fprintln(out, "  wait: 无")
		}
		for _, wait := range allocation.Waits {
			fmt.Fprintf(out, "  wait: attempt=%d kind=%s elapsed_ms=%s\n",
				wait.Attempt, wait.Kind, displayOptionalString(wait.ElapsedMS))
		}
	}
	for _, attempt := range view.Attempts {
		fmt.Fprintf(out, "attempt %d: provider=%s model=%s upstream_model=%s reason=%s started=%s finished=%s elapsed_ms=%s ttft_ms=%s upstream_http=%s status=%s error=%s commit=%s dispatch_started=%s first_text_at=%s generation_ms=%s\n",
			attempt.Number, attempt.Provider, attempt.Model, attempt.UpstreamModel, attempt.Reason, attempt.StartedAt,
			displayOptionalString(attempt.FinishedAt), displayOptionalInt64(attempt.ElapsedMS), displayOptionalInt64(attempt.TTFTMS), displayOptionalInt64(attempt.UpstreamHTTP),
			attempt.Status, displayOptionalString(attempt.ErrorCode), attempt.CommitState,
			displayOptionalBool(attempt.DispatchStarted), displayOptionalString(attempt.FirstTextAt), displayOptionalInt64(attempt.GenerationMS))
		if attempt.Tokens != nil {
			fmt.Fprintf(out, "  tokens: prompt=%s cached=%s output=%s reasoning=%s\n",
				displayOptionalInt64(attempt.Tokens.Prompt), displayOptionalInt64(attempt.Tokens.Cached),
				displayOptionalInt64(attempt.Tokens.Output), displayOptionalInt64(attempt.Tokens.Reasoning))
		}
		if attempt.UpstreamError != nil {
			fmt.Fprintf(out, "  upstream_error: %s\n", *attempt.UpstreamError)
		}
	}
	for _, skip := range view.Skips {
		model := ""
		if skip.Model != "" {
			model = " model=" + skip.Model
		}
		fmt.Fprintf(out, "skip: provider=%s%s reason=%s retry_at=%s\n", skip.Provider, model, skip.Reason, displayOptionalString(skip.RetryAt))
	}
	if usage := view.Usage; usage != nil {
		fmt.Fprintf(out, "usage: known=%t prompt=%s cached=%s output=%s\n",
			usage.Known, displayOptionalInt64(usage.Prompt), displayOptionalInt64(usage.Cached), displayOptionalInt64(usage.Output))
	}
	if response := view.ResponseModel; response != nil {
		fmt.Fprintf(out, "response_model: state=%s returned=%s conflicting=%s\n", response.State, response.ReturnedModel, response.ConflictingModel)
	}
	if diagnostics := view.Diagnostics; diagnostics != nil {
		fmt.Fprintf(out, "diagnostics: state=%s records=%d\n", diagnostics.State, len(diagnostics.Records))
		for _, record := range diagnostics.Records {
			fmt.Fprintf(out, "  diagnostic %d: stage=%s reason=%s source=%s observed=%s upstream_http=%s downstream_http=%s dispatch_started=%s downstream_committed=%s\n",
				record.Attempt, record.Stage, record.Reason, record.Source, record.ObservedAt,
				displayOptionalInt(record.UpstreamHTTP), displayOptionalInt(record.DownstreamHTTP),
				displayOptionalBool(record.DispatchStarted), displayOptionalBool(record.DownstreamCommitted))
		}
	}
	if masking := view.Masking; masking != nil {
		identity := masking.ReusedModelArtifact
		fmt.Fprintf(out, "masking: reused_texts=%d reused_model_sha256=%s reused_target=%s reused_detector_version=%s\n",
			masking.ReusedTexts, sanitizeDisplay(identity.ModelSHA256), sanitizeDisplay(identity.Target), sanitizeDisplay(identity.DetectorVersion))
	}
	if view.LogNote != "" {
		fmt.Fprintf(out, "log_note: %s\n", view.LogNote)
	}
	for _, line := range view.Logs {
		fmt.Fprintf(out, "log: %s\n", line)
	}
}

func displayOptionalBool(value *bool) string {
	if value == nil {
		return "未知"
	}
	return fmt.Sprint(*value)
}

type routeCardView struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Group    string `json:"group,omitempty"`
}

type routeLinkView struct {
	ID       string          `json:"id"`
	Model    string          `json:"model,omitempty"`
	Models   []string        `json:"models,omitempty"`
	Attempts int             `json:"attempts,omitempty"`
	Route    []routeCardView `json:"route,omitempty"`
}

type routeTimeView struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type routeDateView struct {
	Op     string   `json:"op"`
	Values []string `json:"values"`
}

// routeConditionView mirrors the closed schedule condition union. Empty
// members are omitted so the output distinguishes an absent branch.
type routeConditionView struct {
	All     []routeConditionView `json:"all,omitempty"`
	Any     []routeConditionView `json:"any,omitempty"`
	Weekday []int                `json:"weekday,omitempty"`
	Time    *routeTimeView       `json:"time,omitempty"`
	Date    *routeDateView       `json:"date,omitempty"`
}

func buildRouteCondition(condition targetgroup.Condition) routeConditionView {
	view := routeConditionView{Weekday: append([]int(nil), condition.Weekday...)}
	for _, child := range condition.All {
		view.All = append(view.All, buildRouteCondition(child))
	}
	for _, child := range condition.Any {
		view.Any = append(view.Any, buildRouteCondition(child))
	}
	if condition.Time != nil {
		view.Time = &routeTimeView{
			Start: sanitizeDisplay(condition.Time.Start),
			End:   sanitizeDisplay(condition.Time.End),
		}
	}
	if condition.Date != nil {
		view.Date = &routeDateView{Op: sanitizeDisplay(condition.Date.Op), Values: make([]string, 0, len(condition.Date.Values))}
		for _, value := range condition.Date.Values {
			view.Date.Values = append(view.Date.Values, sanitizeDisplay(value))
		}
	}
	return view
}

type routeScheduleView struct {
	ID       string             `json:"id"`
	Name     string             `json:"name,omitempty"`
	Timezone string             `json:"timezone"`
	When     routeConditionView `json:"when"`
}

type routeRuleView struct {
	ID   string              `json:"id"`
	If   string              `json:"if"`
	When *routeConditionView `json:"when,omitempty"`
	Then routeCardView       `json:"then"`
}

type routeGroupView struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Mode    string          `json:"mode,omitempty"`
	Members []routeCardView `json:"members,omitempty"`
	Rules   []routeRuleView `json:"rules,omitempty"`
	Else    *routeCardView  `json:"else,omitempty"`
}

type routeRateView struct {
	Unit  string `json:"unit"`
	Per   string `json:"per"`
	Limit int64  `json:"limit"`
}

type routeLimitsView struct {
	Concurrency *int            `json:"concurrency,omitempty"`
	Rates       []routeRateView `json:"rates,omitempty"`
}

type routeModelView struct {
	Model    string           `json:"model"`
	Upstream string           `json:"upstream,omitempty"`
	Limits   *routeLimitsView `json:"limits,omitempty"`
}

type routeProviderView struct {
	ID       string           `json:"id"`
	Name     string           `json:"name,omitempty"`
	Protocol string           `json:"protocol,omitempty"`
	Preset   string           `json:"preset,omitempty"`
	Host     string           `json:"host"`
	Limits   *routeLimitsView `json:"limits,omitempty"`
	Models   []routeModelView `json:"models,omitempty"`
}

type routesView struct {
	Revision  string              `json:"revision,omitempty"`
	Links     []routeLinkView     `json:"links"`
	Groups    []routeGroupView    `json:"groups"`
	Schedules []routeScheduleView `json:"schedules"`
	Providers []routeProviderView `json:"providers"`
}

func buildRouteCard(provider, model, group string) routeCardView {
	return routeCardView{
		Provider: sanitizeDisplay(provider),
		Model:    sanitizeDisplay(model),
		Group:    sanitizeDisplay(group),
	}
}

func routeDisplayHost(baseURL string) string {
	if strings.TrimSpace(baseURL) == "" {
		return "未知"
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Hostname() == "" {
		return "未知"
	}
	return sanitizeDisplay(parsed.Hostname())
}

func buildRoutesView(doc control.ConfigDocument) routesView {
	view := routesView{
		Revision:  sanitizeDisplay(doc.Revision),
		Links:     make([]routeLinkView, 0, len(doc.Links)),
		Groups:    make([]routeGroupView, 0, len(doc.Groups)),
		Schedules: make([]routeScheduleView, 0, len(doc.Schedules)),
		Providers: make([]routeProviderView, 0, len(doc.Providers)),
	}
	presetHosts := make(map[string]string, len(doc.Presets))
	for _, preset := range doc.Presets {
		presetHosts[preset.ID] = preset.BaseURL
	}
	scheduleConditions := make(map[string]routeConditionView, len(doc.Schedules))
	for _, schedule := range doc.Schedules {
		condition := buildRouteCondition(schedule.When)
		scheduleConditions[schedule.ID] = condition
		view.Schedules = append(view.Schedules, routeScheduleView{
			ID:       sanitizeDisplay(schedule.ID),
			Name:     sanitizeDisplay(schedule.Name),
			Timezone: sanitizeDisplay(schedule.Timezone),
			When:     condition,
		})
	}
	for _, link := range doc.Links {
		item := routeLinkView{
			ID:       sanitizeDisplay(link.ID),
			Model:    sanitizeDisplay(link.Model),
			Models:   make([]string, 0, len(link.Models)),
			Attempts: link.Attempts,
			Route:    make([]routeCardView, 0, len(link.Route)),
		}
		for _, model := range link.Models {
			item.Models = append(item.Models, sanitizeDisplay(model))
		}
		for _, card := range link.Route {
			item.Route = append(item.Route, buildRouteCard(card.Provider, card.Model, card.Group))
		}
		view.Links = append(view.Links, item)
	}
	for _, group := range doc.Groups {
		item := routeGroupView{
			ID:      sanitizeDisplay(group.ID),
			Kind:    sanitizeDisplay(group.Kind),
			Mode:    sanitizeDisplay(group.Mode),
			Members: make([]routeCardView, 0, len(group.Members)),
			Rules:   make([]routeRuleView, 0, len(group.Rules)),
		}
		for _, member := range group.Members {
			item.Members = append(item.Members, buildRouteCard(member.Provider, member.Model, member.Group))
		}
		for _, rule := range group.Rules {
			ruleView := routeRuleView{
				ID:   sanitizeDisplay(rule.ID),
				If:   sanitizeDisplay(rule.If),
				Then: buildRouteCard(rule.Then.Provider, rule.Then.Model, rule.Then.Group),
			}
			if condition, ok := scheduleConditions[rule.If]; ok {
				referenced := condition
				ruleView.When = &referenced
			}
			item.Rules = append(item.Rules, ruleView)
		}
		if group.Else != nil {
			elseCard := buildRouteCard(group.Else.Provider, group.Else.Model, group.Else.Group)
			item.Else = &elseCard
		}
		view.Groups = append(view.Groups, item)
	}
	for _, provider := range doc.Providers {
		baseURL := provider.BaseURL
		if strings.TrimSpace(baseURL) == "" && provider.Preset != nil {
			baseURL = presetHosts[*provider.Preset]
		}
		item := routeProviderView{
			ID:       sanitizeDisplay(provider.ID),
			Name:     sanitizeDisplay(provider.Name),
			Protocol: sanitizeDisplay(string(provider.Protocol)),
			Host:     routeDisplayHost(baseURL),
			Models:   make([]routeModelView, 0, len(provider.Models)),
		}
		if provider.Preset != nil {
			item.Preset = sanitizeDisplay(*provider.Preset)
		}
		if provider.Limits != nil {
			item.Limits = &routeLimitsView{Concurrency: provider.Limits.Concurrency, Rates: make([]routeRateView, 0, len(provider.Limits.Rates))}
			for _, rate := range provider.Limits.Rates {
				item.Limits.Rates = append(item.Limits.Rates, routeRateView{Unit: sanitizeDisplay(rate.Unit), Per: sanitizeDisplay(rate.Per), Limit: rate.Limit})
			}
		}
		for _, model := range provider.Models {
			modelView := routeModelView{Model: sanitizeDisplay(model.Model), Upstream: sanitizeDisplay(model.Upstream)}
			if model.Limits != nil {
				modelView.Limits = &routeLimitsView{Concurrency: model.Limits.Concurrency, Rates: make([]routeRateView, 0, len(model.Limits.Rates))}
				for _, rate := range model.Limits.Rates {
					modelView.Limits.Rates = append(modelView.Limits.Rates, routeRateView{Unit: sanitizeDisplay(rate.Unit), Per: sanitizeDisplay(rate.Per), Limit: rate.Limit})
				}
			}
			item.Models = append(item.Models, modelView)
		}
		view.Providers = append(view.Providers, item)
	}
	return view
}

func (e cliEnv) runRoutes(args []string) int {
	fs := flag.NewFlagSet("routes", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	endpoint := fs.String("endpoint", "", "endpoint filter")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(e.stderr, "usage: sluice routes [--endpoint ID] [--json]")
		return ExitInput
	}
	if *endpoint != "" && !selectionID(*endpoint) {
		return e.fail(ExitInput, "endpoint must be a valid identifier")
	}
	auth, err := e.controlAuth()
	if err != nil {
		return e.failControlRead(err)
	}
	defer clear(auth.Token)
	if err := e.checkControlRelease(auth); err != nil {
		return e.failControlRead(err)
	}
	raw, err := e.callControl(e.ctx, auth, controlRequest{
		Method: http.MethodGet,
		Path:   "/api/v3/config",
		Limit:  1 << 20,
	})
	if err != nil {
		return e.failControlRead(err)
	}
	var doc control.ConfigDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return e.failControlRead(&controlReadError{ExitCode: ExitUnavailable, Code: "control_response_invalid"})
	}
	view := buildRoutesView(doc)
	if *endpoint != "" {
		filtered := make([]routeLinkView, 0, 1)
		for _, link := range view.Links {
			if link.ID == *endpoint {
				filtered = append(filtered, link)
			}
		}
		if len(filtered) == 0 {
			return e.fail(ExitInput, fmt.Sprintf("endpoint %q is not configured", *endpoint))
		}
		view.Links = filtered
	}
	if *asJSON {
		blob, err := json.MarshalIndent(view, "", "  ")
		if err != nil {
			return e.fail(ExitUnavailable, "the route summary could not be encoded")
		}
		fmt.Fprintln(e.stdout, string(blob))
		return ExitSuccess
	}
	printRoutes(e.stdout, view)
	return ExitSuccess
}

// routeAttemptsText keeps the JSON sentinel numeric while the human line names
// the v6 unlimited policy instead of printing a bare -1.
func routeAttemptsText(attempts int) string {
	if attempts == routepolicy.UnlimitedAttempts {
		return "unlimited"
	}
	return fmt.Sprint(attempts)
}

func printRoutes(out io.Writer, view routesView) {
	for _, link := range view.Links {
		fmt.Fprintf(out, "link: %s model=%s attempts=%s\n", link.ID, link.Model, routeAttemptsText(link.Attempts))
		for i, card := range link.Route {
			fmt.Fprintf(out, "  route %d: %s\n", i+1, routeCardText(card))
		}
	}
	for _, group := range view.Groups {
		fmt.Fprintf(out, "group: %s kind=%s", group.ID, group.Kind)
		if group.Mode != "" {
			fmt.Fprintf(out, " mode=%s", group.Mode)
		}
		fmt.Fprintln(out)
		for i, member := range group.Members {
			fmt.Fprintf(out, "  member %d: %s\n", i+1, routeCardText(member))
		}
		for _, rule := range group.Rules {
			fmt.Fprintf(out, "  rule %s: if=%s", rule.ID, rule.If)
			if rule.When != nil {
				fmt.Fprintf(out, " when=%s", routeConditionText(*rule.When))
			}
			fmt.Fprintf(out, " then %s\n", routeCardText(rule.Then))
		}
		if group.Else != nil {
			fmt.Fprintf(out, "  else: %s\n", routeCardText(*group.Else))
		}
	}
	for _, schedule := range view.Schedules {
		fmt.Fprintf(out, "schedule: %s", schedule.ID)
		if schedule.Name != "" {
			fmt.Fprintf(out, " name=%s", schedule.Name)
		}
		fmt.Fprintf(out, " timezone=%s when=%s\n", schedule.Timezone, routeConditionText(schedule.When))
	}
	for _, provider := range view.Providers {
		fmt.Fprintf(out, "provider: %s", provider.ID)
		if provider.Name != "" {
			fmt.Fprintf(out, " name=%s", provider.Name)
		}
		if provider.Protocol != "" {
			fmt.Fprintf(out, " protocol=%s", provider.Protocol)
		}
		if provider.Preset != "" {
			fmt.Fprintf(out, " preset=%s", provider.Preset)
		}
		fmt.Fprintf(out, " host=%s", provider.Host)
		if provider.Limits != nil {
			if provider.Limits.Concurrency != nil {
				fmt.Fprintf(out, " concurrency=%d", *provider.Limits.Concurrency)
			}
			for _, rate := range provider.Limits.Rates {
				fmt.Fprintf(out, " %s=%d", routeRateName(rate), rate.Limit)
			}
		}
		fmt.Fprintln(out)
		for _, model := range provider.Models {
			fmt.Fprintf(out, "  model: %s", model.Model)
			if model.Upstream != "" {
				fmt.Fprintf(out, " upstream=%s", model.Upstream)
			}
			if model.Limits != nil {
				if model.Limits.Concurrency != nil {
					fmt.Fprintf(out, " concurrency=%d", *model.Limits.Concurrency)
				}
				for _, rate := range model.Limits.Rates {
					fmt.Fprintf(out, " %s=%d", routeRateName(rate), rate.Limit)
				}
			}
			fmt.Fprintln(out)
		}
	}
}

func routeConditionText(condition routeConditionView) string {
	parts := make([]string, 0, 5)
	for _, child := range condition.All {
		parts = append(parts, "all("+routeConditionText(child)+")")
	}
	for _, child := range condition.Any {
		parts = append(parts, "any("+routeConditionText(child)+")")
	}
	if len(condition.Weekday) > 0 {
		values := make([]string, 0, len(condition.Weekday))
		for _, weekday := range condition.Weekday {
			values = append(values, fmt.Sprint(weekday))
		}
		parts = append(parts, "weekday=["+strings.Join(values, ",")+"]")
	}
	if condition.Time != nil {
		parts = append(parts, "time="+condition.Time.Start+"-"+condition.Time.End)
	}
	if condition.Date != nil {
		parts = append(parts, "date="+condition.Date.Op+"["+strings.Join(condition.Date.Values, ",")+"]")
	}
	return strings.Join(parts, " ")
}

func routeCardText(card routeCardView) string {
	parts := make([]string, 0, 3)
	if card.Provider != "" {
		parts = append(parts, "provider="+card.Provider)
	}
	if card.Model != "" {
		parts = append(parts, "model="+card.Model)
	}
	if card.Group != "" {
		parts = append(parts, "group="+card.Group)
	}
	return strings.Join(parts, " ")
}

func routeRateName(rate routeRateView) string {
	switch {
	case rate.Unit == "requests" && rate.Per == "minute":
		return "rpm"
	case rate.Unit == "requests" && rate.Per == "second":
		return "rps"
	case rate.Unit == "tokens" && rate.Per == "minute":
		return "tpm"
	case rate.Unit == "tokens" && rate.Per == "second":
		return "tps"
	default:
		return rate.Unit + "/" + rate.Per
	}
}

type briefCoreView struct {
	PID       *int    `json:"pid"`
	Version   *string `json:"version"`
	Commit    *string `json:"commit"`
	StartedAt *string `json:"started_at"`
	Ready     bool    `json:"ready"`
}

type briefLinkView struct {
	Endpoint   string  `json:"endpoint"`
	Current    *string `json:"current"`
	Default    *string `json:"default"`
	Generation string  `json:"generation,omitempty"`
}

type briefConcurrencyView struct {
	Used        int `json:"used"`
	Limit       int `json:"limit"`
	StrongHolds int `json:"strong_holds"`
	WeakHolds   int `json:"weak_holds"`
}

type briefRateView struct {
	Unit  string `json:"unit"`
	Per   string `json:"per"`
	Limit int64  `json:"limit"`
	Used  *int64 `json:"used"`
}

type briefCapacityView struct {
	Scope       string                `json:"scope"`
	Model       *string               `json:"model,omitempty"`
	Waiting     int                   `json:"waiting,omitempty"`
	RetryAt     *string               `json:"retry_at,omitempty"`
	Concurrency *briefConcurrencyView `json:"concurrency"`
	Rates       []briefRateView       `json:"rates"`
}

type briefProviderView struct {
	ID               string              `json:"id"`
	Name             string              `json:"name,omitempty"`
	Health           string              `json:"health"`
	CoolingUntil     *string             `json:"cooling_until,omitempty"`
	TodayRequestsUTC *int64              `json:"today_requests_utc"`
	TodayErrorsUTC   *int64              `json:"today_errors_utc"`
	Capacity         []briefCapacityView `json:"capacity"`
}

type statusBriefView struct {
	Core      briefCoreView       `json:"core"`
	UsageDay  string              `json:"usage_day_utc,omitempty"`
	Links     []briefLinkView     `json:"links"`
	Providers []briefProviderView `json:"providers"`
	Truncated bool                `json:"truncated,omitempty"`
}

type providerHealthSummary struct {
	State   string
	RetryAt *string
}

func healthRank(state string) int {
	switch state {
	case "cooling":
		return 4
	case "auth_error":
		return 3
	case "degraded":
		return 2
	case "healthy":
		return 1
	default:
		return 0
	}
}

func summarizeProviderHealth(observations []health.Observation) providerHealthSummary {
	summary := providerHealthSummary{State: "未知"}
	best := 0
	for _, observation := range observations {
		state := sanitizeDisplay(observation.State)
		rank := healthRank(state)
		if rank == 0 {
			continue
		}
		if rank > best {
			summary.State = state
			summary.RetryAt = observation.RetryAt
			best = rank
		}
	}
	return summary
}

func (e cliEnv) readProviderHealth(auth controlAuth, id string) providerHealthSummary {
	raw, err := e.callControl(e.ctx, auth, controlRequest{
		Method: http.MethodGet,
		Path:   "/api/v3/providers/" + id + "/health",
		Limit:  32 << 10,
	})
	if err != nil {
		return providerHealthSummary{State: "未知"}
	}
	var report control.ProviderHealth
	if err := json.Unmarshal(raw, &report); err != nil {
		return providerHealthSummary{State: "未知"}
	}
	return summarizeProviderHealth(report.Observations)
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	cleaned := sanitizeDisplay(value)
	return &cleaned
}

func buildStatusBrief(snapshot control.Snapshot, providerHealth map[string]providerHealthSummary) statusBriefView {
	view := statusBriefView{
		Core:      briefCoreView{Ready: snapshot.Status.Ready},
		Links:     make([]briefLinkView, 0, len(snapshot.Selections)),
		Providers: make([]briefProviderView, 0, len(snapshot.Providers)),
	}
	if core := snapshot.Core; core != nil {
		pid := core.PID
		version := boundedBuildText(core.Version)
		commit := boundedBuildText(core.Commit)
		started := time.UnixMilli(core.StartedAt).In(time.Local).Format(localTimeLayout)
		view.Core.PID = &pid
		view.Core.Version = &version
		view.Core.Commit = &commit
		view.Core.StartedAt = &started
	}
	for _, selection := range snapshot.Selections {
		view.Links = append(view.Links, briefLinkView{
			Endpoint:   sanitizeDisplay(selection.Endpoint),
			Current:    optionalString(selection.Current),
			Default:    optionalString(selection.Default),
			Generation: sanitizeDisplay(selection.Generation),
		})
	}
	usage := make(map[string]control.ProviderStats, len(snapshot.Providers))
	if snapshot.UsageTodayUTC != nil {
		view.UsageDay = sanitizeDisplay(snapshot.UsageTodayUTC.Day)
		for _, stat := range snapshot.UsageTodayUTC.Providers {
			usage[stat.Provider] = stat
		}
	}
	for _, provider := range snapshot.Providers {
		item := briefProviderView{
			ID:       sanitizeDisplay(provider.ID),
			Name:     sanitizeDisplay(provider.Name),
			Health:   "未知",
			Capacity: make([]briefCapacityView, 0),
		}
		if summary, ok := providerHealth[provider.ID]; ok {
			item.Health = summary.State
			if summary.State == "cooling" {
				item.CoolingUntil = localTimePtr(summary.RetryAt)
			}
		}
		if stat, ok := usage[provider.ID]; ok {
			// The snapshot only exposes the UTC usage day; keep both the label
			// and the JSON key explicit so a local-day reading is impossible.
			requests, errors := stat.Requests, stat.Errors
			item.TodayRequestsUTC = &requests
			item.TodayErrorsUTC = &errors
		}
		if snapshot.Capacity != nil {
			for _, scope := range snapshot.Capacity.Scopes {
				if scope.Provider != provider.ID {
					continue
				}
				capacity := briefCapacityView{
					Scope:   "provider",
					Waiting: scope.Waiting,
					RetryAt: localTimePtr(scope.RetryAt),
					Rates:   make([]briefRateView, 0, len(scope.Rates)),
				}
				if scope.Model != nil {
					capacity.Scope = "model"
					capacity.Model = optionalString(*scope.Model)
				}
				if scope.Concurrency != nil {
					capacity.Concurrency = &briefConcurrencyView{
						Used:        scope.Concurrency.InFlight,
						Limit:       scope.Concurrency.Limit,
						StrongHolds: scope.Concurrency.StrongHolds,
						WeakHolds:   scope.Concurrency.WeakHolds,
					}
				}
				for _, rate := range scope.Rates {
					capacity.Rates = append(capacity.Rates, briefRateView{
						Unit:  sanitizeDisplay(rate.Unit),
						Per:   sanitizeDisplay(rate.Per),
						Limit: rate.Limit,
						Used:  jsSafeIntPtr(rate.Used),
					})
				}
				item.Capacity = append(item.Capacity, capacity)
			}
		}
		view.Providers = append(view.Providers, item)
	}
	return view
}

func briefRateName(rate briefRateView) string {
	return routeRateName(routeRateView{Unit: rate.Unit, Per: rate.Per})
}

func renderStatusBrief(view statusBriefView) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "core: pid=%s version=%s commit=%s started=%s ready=%t\n",
		displayOptionalInt(view.Core.PID), displayOptionalString(view.Core.Version),
		displayOptionalString(view.Core.Commit), displayOptionalString(view.Core.StartedAt), view.Core.Ready)
	if view.UsageDay != "" {
		fmt.Fprintf(&builder, "usage_day_utc: %s\n", view.UsageDay)
	}
	for _, link := range view.Links {
		fmt.Fprintf(&builder, "link: %s current=%s default=%s generation=%s\n",
			link.Endpoint, displayOptionalString(link.Current), displayOptionalString(link.Default), link.Generation)
	}
	for _, provider := range view.Providers {
		fmt.Fprintf(&builder, "provider: %s health=%s", provider.ID, provider.Health)
		if provider.CoolingUntil != nil {
			fmt.Fprintf(&builder, " cooling_until=%s", *provider.CoolingUntil)
		}
		fmt.Fprintf(&builder, " today_requests_utc=%s today_errors_utc=%s",
			displayOptionalInt64(provider.TodayRequestsUTC), displayOptionalInt64(provider.TodayErrorsUTC))
		for _, capacity := range provider.Capacity {
			if capacity.Model != nil {
				fmt.Fprintf(&builder, " model=%s", *capacity.Model)
			}
			if capacity.Concurrency != nil {
				fmt.Fprintf(&builder, " concurrency=%d/%d", capacity.Concurrency.Used, capacity.Concurrency.Limit)
			}
			for _, rate := range capacity.Rates {
				fmt.Fprintf(&builder, " %s=%s/%d", briefRateName(rate), displayOptionalInt64(rate.Used), rate.Limit)
			}
		}
		builder.WriteByte('\n')
	}
	if view.Truncated {
		builder.WriteString("... (truncated)\n")
	}
	return builder.String()
}

// fitStatusBrief drops the least significant rows first so both the text and
// JSON views stay inside the fixed brief budget.
func fitStatusBrief(view statusBriefView) statusBriefView {
	for {
		blob, err := json.MarshalIndent(view, "", "  ")
		text := renderStatusBrief(view)
		if err == nil && len(blob)+1 <= maxBriefBytes && len(text) <= maxBriefBytes {
			return view
		}
		if len(view.Providers) > 0 {
			view.Providers = view.Providers[:len(view.Providers)-1]
			view.Truncated = true
			continue
		}
		if len(view.Links) > 0 {
			view.Links = view.Links[:len(view.Links)-1]
			view.Truncated = true
			continue
		}
		return view
	}
}

func (e cliEnv) runStatusBrief(asJSON bool) int {
	auth, err := e.controlAuth()
	if err != nil {
		return e.failControlRead(err)
	}
	defer clear(auth.Token)
	snapshot, err := e.readSnapshotWithAuth(auth)
	if err != nil {
		return e.failControlRead(err)
	}
	providerHealth := make(map[string]providerHealthSummary, len(snapshot.Providers))
	for _, provider := range snapshot.Providers {
		providerHealth[provider.ID] = e.readProviderHealth(auth, provider.ID)
	}
	view := fitStatusBrief(buildStatusBrief(snapshot, providerHealth))
	if asJSON {
		blob, err := json.MarshalIndent(view, "", "  ")
		if err != nil {
			return e.fail(ExitUnavailable, "the status summary could not be encoded")
		}
		fmt.Fprintln(e.stdout, string(blob))
		return ExitSuccess
	}
	fmt.Fprint(e.stdout, renderStatusBrief(view))
	return ExitSuccess
}
