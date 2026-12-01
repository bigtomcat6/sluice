package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sluice/internal/control"
	"sluice/internal/failurediag"
	"sluice/internal/responsemodel"
	"sluice/internal/store"
)

// failureDiagnostics is the narrow read surface history needs from the private
// failure-evidence database. The runtime owns opening, writing and closing it;
// history never mutates it and never lets its failure change the main response.
type failureDiagnostics interface {
	Lookup(context.Context, string) ([]failurediag.Record, error)
	ListRejections(context.Context, int) ([]failurediag.Record, error)
}

// historyDiagnosticsTimeout bounds the sidecar read so the main detail keeps
// its documented read deadline even when the private database is busy.
const historyDiagnosticsTimeout = 500 * time.Millisecond

type historyCursor struct {
	Epoch  string `json:"epoch"`
	AsOf   string `json:"as_of"`
	Filter string `json:"filter"`
	TimeMS int64  `json:"time"`
	ID     string `json:"id"`
}

var historyID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var historyHash = regexp.MustCompile(`^[a-f0-9]{64}$`)
var historyErrorCode = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

func historyFailure(status int, code string) error {
	return &control.ConfigError{Status: status, Code: code}
}

// historyFailureDetail attaches a sanitized reason; the detail text is built by
// the catalog layer from fixed classes, status codes and configured URLs only.
func historyFailureDetail(status int, code, detail string) error {
	return &control.ConfigError{Status: status, Code: code, Message: detail}
}
func historyForControl(st *store.Store, epoch string, now func() time.Time, diagnostics ...failureDiagnostics) (control.HistoryAPI, error) {
	// The variadic form keeps every existing caller and test source-compatible;
	// production passes the runtime-owned failure-diagnostics store. Zero or
	// more extras are ignored so there is still exactly one evidence source.
	var evidence failureDiagnostics
	if len(diagnostics) > 0 {
		evidence = diagnostics[0]
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return control.HistoryAPI{}, err
	}
	sign := func(raw []byte) []byte {
		m := hmac.New(sha256.New, key[:])
		m.Write([]byte("modelrouter/history-cursor/v1\x00"))
		m.Write(raw)
		return m.Sum(nil)
	}
	encode := func(c historyCursor) string {
		b, _ := json.Marshal(c)
		return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(sign(b))
	}
	decode := func(value string) (historyCursor, error) {
		var c historyCursor
		parts := strings.Split(value, ".")
		if len(value) > 2048 || len(parts) != 2 {
			return c, historyFailure(400, "invalid_cursor")
		}
		b, e := base64.RawURLEncoding.DecodeString(parts[0])
		if e != nil || json.Unmarshal(b, &c) != nil {
			return c, historyFailure(400, "invalid_cursor")
		}
		if c.Epoch != epoch {
			return c, historyFailure(409, "history_cursor_expired")
		}
		sig, e := base64.RawURLEncoding.DecodeString(parts[1])
		if e != nil || !hmac.Equal(sig, sign(b)) {
			return c, historyFailure(400, "invalid_cursor")
		}
		return c, nil
	}
	query := func(ctx context.Context, in control.HistoryQuery) (control.HistoryPage, error) {
		asOf := now().UTC()
		var cursor *historyCursor
		if in.Cursor != "" {
			c, err := decode(in.Cursor)
			if err != nil {
				return control.HistoryPage{}, err
			}
			stamp, err := time.Parse(time.RFC3339Nano, c.AsOf)
			if err != nil {
				return control.HistoryPage{}, historyFailure(400, "invalid_cursor")
			}
			asOf = stamp
			cursor = &c
		}
		q, err := normalizeHistoryQuery(in, asOf)
		if err != nil {
			return control.HistoryPage{}, err
		}
		filter := q
		filter.Limit = 0
		b, _ := json.Marshal(filter)
		hash := sha256.Sum256(b)
		digest := hex.EncodeToString(hash[:])
		if cursor != nil {
			if cursor.Filter != digest {
				return control.HistoryPage{}, historyFailure(400, "invalid_cursor")
			}
			q.AfterTimeMS = &cursor.TimeMS
			q.AfterID = cursor.ID
		}
		data, err := st.QueryHistory(ctx, q)
		if err != nil {
			return control.HistoryPage{}, historyFailure(503, "history_unavailable")
		}
		page := control.HistoryPage{ServerEpoch: epoch, AsOf: asOf.Format(time.RFC3339Nano), Items: []control.RoutingRequest{}, Coverage: control.HistoryCoverage{RetentionDays: 14, TerminalCap: 50000, Live: true}}
		for _, r := range data.Items {
			page.Items = append(page.Items, routingRequestWithAllocation(r, data.Allocations[r.RequestID]))
		}
		setCursor := func() {
			page.NextCursor = nil
			if data.More && len(page.Items) > 0 {
				r := data.Items[len(page.Items)-1]
				at := time.UnixMilli(r.StartedAtMS)
				value := encode(historyCursor{Epoch: epoch, AsOf: page.AsOf, Filter: digest, TimeMS: at.UnixMilli(), ID: r.RequestID})
				page.NextCursor = &value
			}
		}
		setCursor()
		for encoded, _ := json.Marshal(page); len(encoded) > control.MaxHistoryPageBytes; encoded, _ = json.Marshal(page) {
			if len(page.Items) <= 1 {
				return control.HistoryPage{}, historyFailure(503, "history_unavailable")
			}
			page.Items = page.Items[:len(page.Items)-1]
			data.More = true
			setCursor()
		}
		return page, nil
	}
	detail := func(ctx context.Context, id string) (control.HistoryDetail, error) {
		d, err := st.ReadHistoryDetail(ctx, id)
		if err != nil {
			var se *store.Error
			if errors.As(err, &se) && se.Code == store.CodeRequestNotFound {
				return control.HistoryDetail{}, historyFailure(404, "history_not_found")
			}
			return control.HistoryDetail{}, historyFailure(503, "history_unavailable")
		}
		skips := []store.FailoverSkip{}
		if d.Request.FailoverSkips != "" {
			if json.Unmarshal([]byte(d.Request.FailoverSkips), &skips) != nil {
				return control.HistoryDetail{}, historyFailure(503, "history_unavailable")
			}
		}
		attempts := make([]control.HistoryAttempt, len(d.Attempts))
		for i, row := range d.Attempts {
			attempts[i] = historyAttempt(row)
			if failure, ok := st.UpstreamFailure(d.Request.RequestID, row.Number); ok {
				attempts[i].UpstreamError = &control.HistoryUpstreamError{Message: failure.Message, Truncated: failure.Truncated}
			}
		}
		expected := d.Request.UpstreamModel
		if len(d.Attempts) > 0 {
			expected = d.Attempts[len(d.Attempts)-1].UpstreamModel
		}
		request := routingRequest(d.Request)
		request.Allocation = projectAllocationObservation(d.Allocation, d.Request.SelectionGeneration, control.MaxHistoryDetailBytes)
		detail := control.HistoryDetail{Request: request, Decision: d.Decision, Attempts: attempts, Skips: skips, AttemptUsage: attemptUsage(d.Attempts), DispatchStarted: cloneBoolPtr(d.Request.DispatchStarted), ResponseModel: historyResponseModel(d.Request.ResponseModel, expected)}
		detail.Diagnostics = historyDiagnosticsForControl(ctx, evidence, d.Request, d.Attempts, now().UTC())
		detail, ok := fitDetail(detail)
		if !ok {
			return control.HistoryDetail{}, historyFailure(503, "history_unavailable")
		}
		return detail, nil
	}
	rejections := func(ctx context.Context) (control.HistoryRejections, error) {
		at := now().UTC()
		all := control.HistoryRejections{AsOf: at.Format(time.RFC3339Nano), Items: []control.HistoryRejection{}}
		if evidence == nil {
			return control.HistoryRejections{}, historyFailure(503, "history_unavailable")
		}
		readCtx, cancel := context.WithTimeout(ctx, historyDiagnosticsTimeout)
		defer cancel()
		records, err := evidence.ListRejections(readCtx, control.MaxHistoryRejectionItems)
		if err != nil {
			return control.HistoryRejections{}, historyFailure(503, "history_unavailable")
		}
		cutoff := at.Add(-failurediag.StandaloneRetention)
		for _, record := range records {
			if len(all.Items) == control.MaxHistoryRejectionItems {
				break
			}
			if !standaloneRejection(record) || record.ObservedAt.Before(cutoff) {
				continue
			}
			all.Items = append(all.Items, historyRejection(record))
		}
		return all, nil
	}
	return control.HistoryAPI{Query: query, Detail: detail, Rejections: rejections}, nil
}

// historyDiagnosticsForControl attaches the optional sidecar. Main history is
// authoritative and its read already succeeded, so nothing here may turn that
// success into an error. A missing, unreadable or expired sidecar is never an
// empty success: a terminal request or one with expected failure evidence
// reports unavailable, while a clean completed request gets no object at all.
func historyDiagnosticsForControl(ctx context.Context, evidence failureDiagnostics, row store.TurnRequestRecord, attempts []store.AttemptRecord, now time.Time) *control.HistoryDiagnostics {
	byNumber := make(map[int]string, len(attempts))
	hasInterruptedAttempt := false
	for _, attempt := range attempts {
		byNumber[int(attempt.Number)] = attempt.Status
		// Only an attempt the sidecar can represent can explain an
		// interruption; a later ordinary attempt stays main-history-only.
		hasInterruptedAttempt = hasInterruptedAttempt || attempt.Status == "interrupted" && attempt.Number <= failurediag.MaxAttemptNo
	}
	expected := expectedDiagnosticAttempts(row, byNumber)
	terminal := row.Status == "failed" || row.Status == "cancelled" || row.Status == "interrupted"
	if len(expected) == 0 && row.Status == "completed" {
		return nil
	}
	unavailable := &control.HistoryDiagnostics{State: "unavailable", Records: []control.HistoryDiagnostic{}}
	if evidence == nil {
		if terminal || len(expected) > 0 {
			return unavailable
		}
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, historyDiagnosticsTimeout)
	defer cancel()
	records, err := evidence.Lookup(readCtx, row.RequestID)
	if err != nil {
		if terminal || len(expected) > 0 {
			return unavailable
		}
		return nil
	}
	// Linked evidence is promised only while now < parent.started_at_ms + 72h.
	// After that window an empty or raced read is not evidence that no failure
	// happened, so it must not be reported as available or absent.
	if now.Sub(time.UnixMilli(row.StartedAtMS)) >= failurediag.LinkedRetention {
		if terminal || len(expected) > 0 {
			return unavailable
		}
		return nil
	}
	cutoff := now.Add(-failurediag.LinkedRetention)
	mapped := make([]control.HistoryDiagnostic, 0, len(records))
	found := make(map[int]bool, len(records))
	for _, record := range records {
		if record.ObservedAt.Before(cutoff) || !diagnosticRecordApplies(record, row, byNumber) {
			continue
		}
		mapped = append(mapped, historyDiagnostic(record))
		found[record.AttemptNo] = true
	}
	if len(mapped) == 0 {
		// A terminal request has no readable evidence. Reporting an empty
		// available object here would claim a successful read that proved
		// nothing, most importantly for a recovered interrupted request.
		if terminal || len(expected) > 0 {
			return unavailable
		}
		return nil
	}
	if row.Status == "interrupted" && !hasInterruptedAttempt {
		// A crash between attempts can interrupt only the parent. Earlier
		// evidence is useful but cannot explain the interruption.
		return &control.HistoryDiagnostics{State: "partial", Records: mapped}
	}
	for number := range expected {
		if !found[number] {
			return &control.HistoryDiagnostics{State: "partial", Records: mapped}
		}
	}
	return &control.HistoryDiagnostics{State: "available", Records: mapped}
}

// expectedDiagnosticAttempts derives the slots the producer must have filled
// from the pristine main rows only: every failed attempt, every interrupted
// attempt when the request itself was recovered as interrupted, or attempt 0
// when a failed request never reached dispatch. The sidecar records only
// attempt ordinals 0..failurediag.MaxAttemptNo, so ordinary attempts beyond
// that boundary stay in main history but cannot be expected evidence.
// Cancellation evidence is allowed but never required, because the client can
// cancel before any local failure is observed.
func expectedDiagnosticAttempts(row store.TurnRequestRecord, byNumber map[int]string) map[int]bool {
	expected := make(map[int]bool, len(byNumber))
	if len(byNumber) == 0 {
		if row.Status == "failed" {
			expected[0] = true
		}
		return expected
	}
	for number, status := range byNumber {
		if number > failurediag.MaxAttemptNo {
			continue
		}
		if status == "failed" || (row.Status == "interrupted" && status == "interrupted") {
			expected[number] = true
		}
	}
	return expected
}

// diagnosticRecordApplies rejects contradictory evidence for an attempt that
// did not itself fail and any attempt the main rows cannot explain. Attempt 0
// exists only for a terminal request with no attempt rows; an admission
// rejection can still be linked when its main request row exists, so it stays
// visible for that already-admitted request while the standalone list serves
// the ones with no parent.
func diagnosticRecordApplies(record failurediag.Record, row store.TurnRequestRecord, byNumber map[int]string) bool {
	if record.AttemptNo == 0 {
		terminal := row.Status == "failed" || row.Status == "cancelled" || row.Status == "interrupted"
		return terminal && len(byNumber) == 0
	}
	if record.Rejected {
		return false
	}
	status, ok := byNumber[record.AttemptNo]
	if !ok {
		return false
	}
	switch status {
	case "failed", "cancelled", "interrupted":
		return true
	default:
		return false
	}
}

func historyDiagnostic(record failurediag.Record) control.HistoryDiagnostic {
	out := control.HistoryDiagnostic{
		AttemptNo:    record.AttemptNo,
		Stage:        string(record.Stage),
		Reason:       string(record.Reason),
		Source:       diagnosticSource(record),
		ObservedAtMS: record.ObservedAt.UnixMilli(),
	}
	if record.UpstreamStatus != 0 {
		value := record.UpstreamStatus
		out.UpstreamHTTP = &value
	}
	if record.DownstreamStatus != 0 {
		value := record.DownstreamStatus
		out.DownstreamHTTP = &value
	}
	if record.Dispatch != failurediag.DispatchUnknown {
		value := record.Dispatch == failurediag.DispatchYes
		out.DispatchStarted = &value
	}
	if record.Commit != failurediag.CommitUnknown {
		value := record.Commit == failurediag.CommitYes
		out.DownstreamCommitted = &value
	}
	return out
}

// diagnosticSource names the plane that actually made the statement. A known
// upstream HTTP rejection or error envelope is the upstream's statement; a
// transport, parser, admission or recovery observation is Core's own, even
// when the upstream had already returned HTTP 200. An undispatched record can
// never be an upstream statement, so a prehistory HTTP rejection stays Core's.
func diagnosticSource(record failurediag.Record) string {
	if record.Dispatch == failurediag.DispatchNo || record.Source == failurediag.SourceRecovery {
		return "router"
	}
	switch record.Reason {
	case failurediag.ReasonHTTP, failurediag.ReasonUpstreamStream:
		return "upstream"
	default:
		return "router"
	}
}

func standaloneRejection(record failurediag.Record) bool {
	return record.Rejected && record.AttemptNo == 0 &&
		record.Source == failurediag.SourcePrehistory && record.Stage == failurediag.StagePrehistory
}

func historyRejection(record failurediag.Record) control.HistoryRejection {
	out := control.HistoryRejection{
		DiagnosticID: record.RequestID,
		Stage:        string(record.Stage),
		Reason:       string(record.Reason),
		Source:       "router",
		ObservedAtMS: record.ObservedAt.UnixMilli(),
	}
	if record.UpstreamStatus != 0 {
		value := record.UpstreamStatus
		out.UpstreamHTTP = &value
	}
	if record.DownstreamStatus != 0 {
		value := record.DownstreamStatus
		out.DownstreamHTTP = &value
	}
	return out
}
func normalizeHistoryQuery(in control.HistoryQuery, at time.Time) (store.HistoryQuery, error) {
	invalid := func() (store.HistoryQuery, error) {
		return store.HistoryQuery{}, historyFailure(400, "invalid_request")
	}
	from, to := at.Add(-14*24*time.Hour), at
	for _, pair := range []struct {
		raw string
		dst *time.Time
	}{{in.From, &from}, {in.To, &to}} {
		if pair.raw != "" {
			parsed, err := time.Parse(time.RFC3339Nano, pair.raw)
			if err != nil || !strings.HasSuffix(pair.raw, "Z") {
				return invalid()
			}
			*pair.dst = parsed
		}
	}
	if in.From == "" && in.To != "" {
		from = to.Add(-14 * 24 * time.Hour)
	}
	if from.UnixMilli() < 0 {
		from = time.UnixMilli(0)
	}
	if !from.Before(to) || to.After(at) || to.Sub(from) > 14*24*time.Hour || to.UnixMilli() <= from.UnixMilli() {
		return invalid()
	}
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 100 {
		return invalid()
	}
	for _, id := range []string{in.Endpoint, in.Provider, in.Model} {
		if id != "" && !historyID.MatchString(id) {
			return invalid()
		}
	}
	if in.SessionHash != "" && !historyHash.MatchString(in.SessionHash) || in.ErrorCode != "" && !historyErrorCode.MatchString(in.ErrorCode) {
		return invalid()
	}
	if in.Status != "" && in.Status != "inflight" && in.Status != "completed" && in.Status != "failed" && in.Status != "cancelled" && in.Status != "interrupted" {
		return invalid()
	}
	return store.HistoryQuery{FromMS: from.UnixMilli(), ToMS: to.UnixMilli(), Limit: limit, Endpoint: in.Endpoint, Provider: in.Provider, Model: in.Model, SessionHash: in.SessionHash, Status: in.Status, ErrorCode: in.ErrorCode}, nil
}
func routingRequest(r store.TurnRequestRecord) control.RoutingRequest {
	return control.RoutingRequest{ClientSession: routingClientSession(r.ClientSession), ActiveProvider: cloneStringPtr(r.ActiveProvider), EffectiveProvider: cloneStringPtr(r.EffectiveProvider), EffectiveUpstream: cloneStringPtr(r.EffectiveUpstream), AttemptCount: r.AttemptCount, FailoverState: r.FailoverState, Model: r.ModelID, RequestID: r.RequestID, SessionHash: r.SessionHash, Endpoint: r.EndpointID, Provider: r.ProviderID, UpstreamModel: r.UpstreamModel, Turn: r.TurnKind, Decision: r.Decision, SelectionGeneration: strconv.FormatInt(r.SelectionGeneration, 10), StartedAt: time.UnixMilli(r.StartedAtMS).UTC().Format(time.RFC3339Nano), DispatchAt: rfc3339Ptr(r.DispatchAtMS), FinishedAt: rfc3339Ptr(r.FinishedAtMS), FirstByteAt: rfc3339Ptr(r.FirstByteAtMS), DurationMS: jsSafeIntPtr(r.DurationMS), TTFTMS: jsSafeIntPtr(r.TTFTMS), UpstreamStatus: jsSafeIntPtr(r.UpstreamStatus), FirstTextAtMS: jsSafeIntPtr(r.FirstTextAtMS), AnswerGenerationMS: jsSafeIntPtr(r.AnswerGenerationMS), Status: r.Status, CommitState: r.CommitState, ErrorCode: cloneStringPtr(r.ErrorCode), Usage: control.Usage{PromptTokens: jsSafeIntPtr(r.PromptTokens), CachedTokens: jsSafeIntPtr(r.CachedTokens), OutputTokens: jsSafeIntPtr(r.OutputTokens), ReasoningTokens: jsSafeIntPtr(r.ReasoningTokens), State: cloneStringPtr(r.UsageState)}, PatienceWaitMS: jsSafeIntPtr(r.PatienceWaitMS), ImageFallback: cloneStringPtr(r.ImageFallback), ImagesDescribed: jsSafeIntPtr(r.ImagesDescribed), ImagesDescribedCached: jsSafeIntPtr(r.ImagesDescribedCached), DescriberProviderID: cloneStringPtr(r.DescriberProviderID), DescriberModelID: cloneStringPtr(r.DescriberModelID), DescriberPromptTokens: jsSafeIntPtr(r.DescriberPromptTokens), DescriberOutputTokens: jsSafeIntPtr(r.DescriberOutputTokens), DescriberMS: jsSafeIntPtr(r.DescriberMS), CtxSystemTokens: jsSafeIntPtr(r.CtxSystemTokens), CtxToolsTokens: jsSafeIntPtr(r.CtxToolsTokens), CtxReadTokens: jsSafeIntPtr(r.CtxReadTokens), CtxToolResultTokens: jsSafeIntPtr(r.CtxToolResultTokens), CtxConversationTokens: jsSafeIntPtr(r.CtxConversationTokens), CtxImageTokens: jsSafeIntPtr(r.CtxImageTokens)}
}

// routingClientSession detaches the stored observation from the caller's record;
// absence stays absent (omitted), never an empty object.
func routingClientSession(c *store.ClientSession) *control.ClientSession {
	if c == nil {
		return nil
	}
	return &control.ClientSession{Client: c.Client, ID: c.ID}
}

// Prefer the complete allocation observation when it fits without optional
// messages, then keep as many recent messages as the byte budget allows.
func fitDetailUpstreamErrors(detail control.HistoryDetail) (control.HistoryDetail, bool) {
	encoded, err := json.Marshal(detail)
	if err != nil {
		return control.HistoryDetail{}, false
	}
	bytes := len(encoded)
	if bytes <= control.MaxHistoryDetailBytes {
		return detail, true
	}
	messageBytes := make([]int, len(detail.Attempts))
	baseline := bytes
	for i, attempt := range detail.Attempts {
		if attempt.UpstreamError != nil {
			raw, _ := json.Marshal(attempt.UpstreamError)
			messageBytes[i] = len(`,"upstream_error":`) + len(raw)
			baseline -= messageBytes[i]
		}
	}
	if baseline > control.MaxHistoryDetailBytes && detail.Request.Allocation != nil {
		raw, _ := json.Marshal(detail.Request.Allocation)
		width := len(`,"allocation":`) + len(raw)
		detail.Request.Allocation = nil
		bytes -= width
		baseline -= width
	}
	if baseline > control.MaxHistoryDetailBytes {
		return control.HistoryDetail{}, false
	}
	for i, width := range messageBytes {
		if bytes <= control.MaxHistoryDetailBytes {
			break
		}
		detail.Attempts[i].UpstreamError = nil
		bytes -= width
	}
	return detail, true
}

// fitDetail applies the existing detail budget in two steps. First the
// memory-only upstream messages are trimmed by the unchanged rule while the
// complete detail is measured. If no message is left and the detail is still
// over budget, the optional diagnostics object is dropped whole and the
// remaining baseline is measured again: a silently shortened diagnostic set
// would misstate what was recorded. An oversized baseline without either
// additive object stays unavailable.
func fitDetail(detail control.HistoryDetail) (control.HistoryDetail, bool) {
	fitted, ok := fitDetailUpstreamErrors(detail)
	if ok {
		return fitted, true
	}
	// The failed pass returns a zero value; only the new object is removed here
	// so the existing facts and the old failure result stay untouched.
	detail.Diagnostics = nil
	return fitDetailUpstreamErrors(detail)
}

// Keep exact int64 facts in storage; only the control representation becomes
// unknown when JavaScript cannot represent a nullable value without rounding.
func historyAttempt(row store.AttemptRecord) control.HistoryAttempt {
	return control.HistoryAttempt{
		ResponseModel: historyResponseModel(row.ResponseModel, row.UpstreamModel),
		RequestID:     row.RequestID, Number: row.Number, Provider: row.Provider, Model: row.Model,
		UpstreamModel: row.UpstreamModel, ConfigRevision: row.ConfigRevision, Reason: row.Reason,
		StartedAtMS: row.StartedAtMS, FinishedAtMS: jsSafeIntPtr(row.FinishedAtMS), RecoveredAtMS: jsSafeIntPtr(row.RecoveredAtMS),
		TTFTMS: jsSafeIntPtr(row.TTFTMS), UpstreamStatus: jsSafeIntPtr(row.UpstreamStatus), Status: row.Status,
		ErrorCode: cloneStringPtr(row.ErrorCode), CommitState: row.CommitState, PromptTokens: jsSafeIntPtr(row.PromptTokens),
		CachedTokens: jsSafeIntPtr(row.CachedTokens), OutputTokens: jsSafeIntPtr(row.OutputTokens), UsageState: cloneStringPtr(row.UsageState),
		ReasoningTokens: jsSafeIntPtr(row.ReasoningTokens), FirstTextAtMS: jsSafeIntPtr(row.FirstTextAtMS), AnswerGenerationMS: jsSafeIntPtr(row.AnswerGenerationMS),
		DispatchStarted:      cloneBoolPtr(row.DispatchStarted),
		FirstTokenDeadlineMS: jsSafeIntPtr(row.FirstTokenDeadlineMS), UpstreamWhole: cloneBoolPtr(row.UpstreamWhole),
	}
}

func historyResponseModel(o *responsemodel.Observation, expected string) *control.HistoryResponseModel {
	if o == nil {
		return nil
	}
	state := "match"
	switch {
	case o.ConflictingModel != "":
		state = "conflict"
	case o.Invalid:
		state = "invalid"
	case o.ReturnedModel == "":
		state = "missing"
	case o.ReturnedModel != expected:
		state = "different"
	}
	return &control.HistoryResponseModel{ReturnedModel: o.ReturnedModel, ConflictingModel: o.ConflictingModel, State: state}
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func attemptUsage(rows []store.AttemptRecord) *control.AttemptUsageTotal {
	if len(rows) == 0 {
		return nil
	}
	out := &control.AttemptUsageTotal{}
	var p, c, o int64
	for _, r := range rows {
		if r.UsageState == nil || *r.UsageState != "complete" || r.PromptTokens == nil || r.CachedTokens == nil || r.OutputTokens == nil {
			return out
		}
		const max = 9007199254740991
		if *r.PromptTokens > max-p || *r.CachedTokens > max-c || *r.OutputTokens > max-o {
			return out
		}
		p += *r.PromptTokens
		c += *r.CachedTokens
		o += *r.OutputTokens
	}
	out.Known = true
	out.PromptTokens = &p
	out.CachedTokens = &c
	out.OutputTokens = &o
	return out
}
