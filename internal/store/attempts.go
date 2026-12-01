package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sluice/internal/jsonstrict"
	"sluice/internal/responsemodel"
	"reflect"
	"time"
)

// attemptWriteTimeout bounds one attempt-metadata transaction. It matches the
// writable pool's SQLite busy timeout: SQLite has one writer and the gateway
// may admit MaxConcurrentRequests requests at once, so a write can legitimately
// wait behind its peers. A shorter outer deadline aborts before SQLite's own
// lock wait completes and spuriously latches telemetry degradation.
const attemptWriteTimeout = time.Duration(busyTimeout) * time.Millisecond

// ErrSkipLimit reports that this request already recorded the maximum number
// of local skips for any reason. The dispatcher treats it as
// all-candidates-skipped rather than a storage failure.
var ErrSkipLimit = errors.New("failover skip limit reached")

// The local reasons a provider/target is skipped without consuming an attempt.
// Cooling/capacity are provider-scoped and share the legacy provider key.
// Image skips are instance-target-scoped, so their model is part of the key;
// one provider can serve an image-capable model and a text-only one.
const (
	SkipReasonCooling          = "cooling_skip"
	SkipReasonCapacity         = "capacity_skip"
	SkipReasonImageUnsupported = "image_unsupported"
	SkipReasonImageRefused     = "image_refused"
)

type AttemptStart struct {
	// Instance is a Core-owned opt-in; legacy/allocation retain the parent-model fence.
	Instance                                           bool `json:"-"`
	RequestID                                          string
	Number                                             int64
	ProviderID, ModelID, UpstreamModel, ConfigRevision string
	StartedAtMS                                        int64
	Reason                                             string
	// QuotaSequenceID is the caller's explicit quota scope incarnation. Zero
	// means unclassified: it is stored as NULL and never guessed into a later
	// rotated sequence.
	QuotaSequenceID int64
	// Allocation is the optional frozen observation snapshot. When present it
	// is written in the same transaction as the attempt row, so a failed
	// observation write never leaves a send permit behind.
	Allocation *AllocationRecord
	// FirstTokenDeadlineMS is this attempt's effective first-token deadline;
	// nil means no timer. UpstreamWhole records a whole-upstream dispatch.
	FirstTokenDeadlineMS *int64
	UpstreamWhole        *bool
}
type AttemptOutcome struct {
	RequestID              string
	Number                 int64
	FinishedAtMS           int64
	Status, CommitState    string
	UpstreamStatus, TTFTMS *int64
	ErrorCode              *string
	Usage                  CompletionUsage
	// Answer-TPS timing facts are per-attempt observations of new records only.
	FirstTextAtMS, AnswerGenerationMS *int64 `json:",omitempty"`
	// DispatchStarted is nil when the transport call is unknown. Unknown is
	// omitted from the finalization digest payload so an equal pre-upgrade retry
	// still reproduces its original hash.
	DispatchStarted *bool                      `json:",omitempty"`
	ResponseModel   *responsemodel.Observation `json:",omitempty"`
}
type AttemptRecord struct {
	ResponseModel  *responsemodel.Observation `json:"-"`
	RequestID      string                     `json:"-"`
	Number         int64                      `json:"number"`
	Provider       string                     `json:"provider"`
	Model          string                     `json:"model"`
	UpstreamModel  string                     `json:"upstream_model"`
	ConfigRevision string                     `json:"config_revision"`
	Reason         string                     `json:"reason"`
	StartedAtMS    int64                      `json:"started_at_ms"`
	FinishedAtMS   *int64                     `json:"finished_at_ms"`
	RecoveredAtMS  *int64                     `json:"recovered_at_ms"`
	TTFTMS         *int64                     `json:"ttft_ms"`
	UpstreamStatus *int64                     `json:"upstream_status"`
	Status         string                     `json:"status"`
	ErrorCode      *string                    `json:"error_code"`
	CommitState    string                     `json:"downstream_commit_state"`
	PromptTokens   *int64                     `json:"prompt_tokens"`
	CachedTokens   *int64                     `json:"cached_tokens"`
	OutputTokens   *int64                     `json:"output_tokens"`
	// Answer-TPS facts are absent on older records (nil unknown).
	ReasoningTokens    *int64  `json:"reasoning_tokens,omitempty"`
	FirstTextAtMS      *int64  `json:"first_text_at_ms,omitempty"`
	AnswerGenerationMS *int64  `json:"answer_generation_ms,omitempty"`
	UsageState         *string `json:"usage_state"`
	// dispatch_started reaches the v3 history detail in the control task, which
	// owns the wire schema; storage alone must not widen the frozen contract.
	DispatchStarted      *bool `json:"-"`
	FirstTokenDeadlineMS *int64
	UpstreamWhole        *bool
}
type FailoverSkip struct {
	Provider string `json:"provider"`
	// Model is present only for an instance-target skip (image capability or
	// runtime image refusal), where provider alone cannot identify the target.
	Model     string `json:"model,omitempty"`
	Reason    string `json:"reason"`
	RetryAtMS *int64 `json:"retry_at_ms"`
}
type FailoverFinalization struct {
	Completion                           Completion
	FinalAttempt                         *AttemptOutcome
	EffectiveProvider, EffectiveUpstream *string
	MoveBinding                          bool `json:"-"`
	// AllocationTargetGuard is a lock-free, memory-only target proof checked
	// under the publication writer transaction. It is never terminal metadata.
	AllocationTargetGuard func(activeDiskRevision string) bool `json:"-"`
	State                 string
	// Allocation carries the frozen decisions and actual path for the optional
	// allocation-node rebind. AllocationRecord is the frozen terminal
	// observation; both are omitted when nil so pre-allocation digests stay
	// byte-identical.
	Allocation       *AllocationFinalization `json:",omitempty"`
	AllocationRecord *AllocationRecord       `json:",omitempty"`
}
type BindingResult struct{ Owner, Moved, AlreadyFinalized bool }

func validFailoverState(v any) bool {
	return v == "none" || v == "attempting" || v == "not_needed" || v == "used" || v == "failed" || v == "all_cooling"
}
func validFailoverSkipReason(reason string) bool {
	return reason == SkipReasonCooling || reason == SkipReasonCapacity || reason == SkipReasonImageUnsupported || reason == SkipReasonImageRefused
}
func isImageSkipReason(reason string) bool {
	return reason == SkipReasonImageUnsupported || reason == SkipReasonImageRefused
}
func validFailoverSkips(raw string) bool {
	if len(raw) > maxFailoverSkipsBytes || jsonstrict.CheckNoDuplicateKeys([]byte(raw)) != nil {
		return false
	}
	var rows []map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &rows) != nil || rows == nil || len(rows) > MaxFailoverSkips {
		return false
	}
	for _, fields := range rows {
		if len(fields) != 3 && len(fields) != 4 || fields["provider"] == nil || fields["reason"] == nil || fields["retry_at_ms"] == nil {
			return false
		}
		if len(fields) == 4 && fields["model"] == nil {
			return false
		}
	}
	var skips []FailoverSkip
	if json.Unmarshal([]byte(raw), &skips) != nil {
		return false
	}
	seen := map[string]bool{}
	for _, s := range skips {
		image := isImageSkipReason(s.Reason)
		if !configuredIDRE.MatchString(s.Provider) || !validFailoverSkipReason(s.Reason) || s.RetryAtMS != nil && *s.RetryAtMS < 0 ||
			image != (s.Model != "") || s.Model != "" && !configuredIDRE.MatchString(s.Model) {
			return false
		}
		key := s.Provider
		if s.Model != "" {
			key += "\x00" + s.Model
		}
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}
func (s *Store) StartAttempt(ctx context.Context, a AttemptStart) error {
	defer s.observeOperationSince(OperationStartAttempt, time.Now())
	if !validHex(a.RequestID, 32) || a.Number < 1 || a.Number > MaxAttempts || !configuredIDRE.MatchString(a.ProviderID) || !configuredIDRE.MatchString(a.ModelID) || !validUpstreamModel(a.UpstreamModel) || !validHex(a.ConfigRevision, 64) || a.StartedAtMS < 0 || a.QuotaSequenceID < 0 || !validHotField("reason", a.Reason) || a.FirstTokenDeadlineMS != nil && *a.FirstTokenDeadlineMS < 0 {
		return storeErr(CodeInvalidInput, "attempt metadata invalid")
	}
	var observation *AllocationRecord
	if a.Allocation != nil {
		normalized, err := normalizeAllocationRecord(*a.Allocation)
		if err != nil {
			return err
		}
		if normalized.Scope != "allocation" {
			return storeErr(CodeInvalidInput, "attempt allocation scope invalid")
		}
		// The caller sends the current ordinal as a delta. Earlier facts stay
		// in the store's authoritative base/overflow evidence; supplying one
		// is only a replay assertion, never a required cumulative prefix.
		current := false
		for _, attempt := range normalized.Attempts {
			if attempt.Number == a.Number {
				current = true
			}
			if attempt.Number > a.Number {
				return storeErr(CodeInvalidInput, "attempt allocation evidence ahead")
			}
		}
		if !current {
			return storeErr(CodeInvalidInput, "attempt allocation evidence missing")
		}
		observation = &normalized
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return hotWriteError(e)
	}
	defer tx.Rollback()
	r, e := loadTurnRequest(ctx, tx, a.RequestID)
	if e != nil {
		return e
	}
	if r.Status != "inflight" || (!a.Instance || a.Allocation != nil) && r.ModelID != a.ModelID || r.ConfigRevision != a.ConfigRevision || r.AttemptCount+1 != a.Number {
		return storeErr(CodeCompletionConflict, "attempt order invalid")
	}
	var quotaSequence any
	if a.QuotaSequenceID != 0 {
		var sequenceProvider string
		if err := tx.QueryRowContext(ctx, `SELECT provider_id FROM quota_sequences WHERE sequence_id=?`, a.QuotaSequenceID).Scan(&sequenceProvider); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return storeErr(CodeInvalidInput, "attempt quota sequence missing")
			}
			return hotWriteError(err)
		}
		if sequenceProvider != a.ProviderID {
			return storeErr(CodeInvalidInput, "attempt quota sequence provider differs")
		}
		quotaSequence = a.QuotaSequenceID
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO request_attempts(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,status,downstream_commit_state,quota_sequence_id,first_token_deadline_ms,upstream_whole) VALUES(?,?,?,?,?,?,?,?,'inflight','no',?,?,?)`, a.RequestID, a.Number, a.ProviderID, a.ModelID, a.UpstreamModel, a.ConfigRevision, a.Reason, a.StartedAtMS, quotaSequence, a.FirstTokenDeadlineMS, hotBoolValue(a.UpstreamWhole))
	if e != nil {
		return hotWriteError(e)
	}
	_, e = tx.ExecContext(ctx, "UPDATE request_records SET attempt_count=?,failover_state='attempting',active_provider=? WHERE request_id=?", a.Number, a.ProviderID, a.RequestID)
	if e != nil {
		return hotWriteError(e)
	}
	// The attempt row is the send permission. A failed observation write rolls
	// it back with the request update, so no permit survives a partial write.
	if observation != nil {
		if e = writeAllocationRecordTxWithAttempt(ctx, tx, a.RequestID, *observation, false, a.Number); e != nil {
			return e
		}
	}
	// The first attempt also removes the parent's legacy contribution, so both
	// start times are registered, and only a successful commit invalidates.
	fence := s.beginSnapshotUsageWrite(ctx, a.StartedAtMS, r.StartedAtMS)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	fence.commit()
	return nil
}
func scanAttempt(scanner rowScanner) (AttemptRecord, error) {
	v, e := scanHotRow(scanner, "request_attempts")
	if e != nil {
		return AttemptRecord{}, e
	}
	return AttemptRecord{RequestID: v[0].(string), Number: v[1].(int64), Provider: v[2].(string), Model: v[3].(string), UpstreamModel: v[4].(string), ConfigRevision: v[5].(string), Reason: v[6].(string), StartedAtMS: v[7].(int64), FinishedAtMS: hotInt(v[8]), RecoveredAtMS: hotInt(v[9]), TTFTMS: hotInt(v[10]), UpstreamStatus: hotInt(v[11]), Status: v[12].(string), ErrorCode: hotString(v[13]), CommitState: v[14].(string), PromptTokens: hotInt(v[15]), CachedTokens: hotInt(v[16]), OutputTokens: hotInt(v[17]), UsageState: hotString(v[18]), DispatchStarted: hotBool(v[19]), ResponseModel: responseModelFromValue(v[20]), ReasoningTokens: hotInt(v[21]), FirstTextAtMS: hotInt(v[22]), AnswerGenerationMS: hotInt(v[23]), FirstTokenDeadlineMS: hotInt(v[25]), UpstreamWhole: hotBool(v[26])}, nil
}

// finalAttemptTx reads the one durable attempt row that owns the frozen final
// attempt. A missing row is proven terminal evidence: a retried payload can
// never recreate it. Any other read failure keeps its own cause and
// classification, such as a deadline or busy error, so a caller's retry policy
// still sees it as transient instead of a logical conflict.
func finalAttemptTx(ctx context.Context, tx *sql.Tx, requestID string, attemptNo int64) (AttemptRecord, error) {
	last, err := scanAttempt(tx.QueryRowContext(ctx, "SELECT "+hotProjection("request_attempts")+" FROM request_attempts WHERE request_id=? AND attempt_no=?", requestID, attemptNo))
	if errors.Is(err, sql.ErrNoRows) {
		return AttemptRecord{}, storeErr(CodeCompletionConflict, "final attempt missing")
	}
	return last, err
}
func readAttempts(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, id string) ([]AttemptRecord, error) {
	out := []AttemptRecord{}
	rows, e := q.QueryContext(ctx, "SELECT "+hotProjection("request_attempts")+" FROM request_attempts WHERE request_id=? ORDER BY attempt_no LIMIT ?", id, MaxAttempts)
	if e != nil {
		return nil, hotWriteError(e)
	}
	defer rows.Close()
	for rows.Next() {
		r, e := scanAttempt(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	if len(out) > MaxAttempts {
		return nil, storeErr(CodeSchemaMalformed, "attempt count invalid")
	}
	return out, rows.Err()
}
func (s *Store) ReadAttempts(ctx context.Context, id string) ([]AttemptRecord, error) {
	if !validHex(id, 32) {
		return nil, storeErr(CodeInvalidInput, "request id invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	return readAttempts(ctx, s.readDB, id)
}
func validateAttemptOutcome(a AttemptOutcome) error {
	c := Completion{RequestID: a.RequestID, FinishedAtMS: &a.FinishedAtMS, Status: a.Status, CommitState: a.CommitState, UpstreamStatus: a.UpstreamStatus, ErrorCode: a.ErrorCode, TTFTMS: a.TTFTMS, FirstTextAtMS: a.FirstTextAtMS, AnswerGenerationMS: a.AnswerGenerationMS, Usage: a.Usage, ResponseModel: a.ResponseModel}
	if a.Number < 1 || a.Number > MaxAttempts {
		return storeErr(CodeInvalidInput, "attempt number invalid")
	}
	return validateCompletion(c)
}

// finishAttemptTx returns the attempt's own start time so callers can fence the
// in-memory day prefix after the commit.
func finishAttemptTx(ctx context.Context, tx *sql.Tx, a AttemptOutcome) (int64, error) {
	row, e := scanAttempt(tx.QueryRowContext(ctx, "SELECT "+hotProjection("request_attempts")+" FROM request_attempts WHERE request_id=? AND attempt_no=?", a.RequestID, a.Number))
	if e != nil {
		return 0, e
	}
	if row.Status != "inflight" {
		same := row.FinishedAtMS != nil && *row.FinishedAtMS == a.FinishedAtMS && row.Status == a.Status && row.CommitState == a.CommitState && reflect.DeepEqual(row.UpstreamStatus, a.UpstreamStatus) && reflect.DeepEqual(row.ErrorCode, a.ErrorCode) && reflect.DeepEqual(row.TTFTMS, a.TTFTMS) && reflect.DeepEqual(row.FirstTextAtMS, a.FirstTextAtMS) && reflect.DeepEqual(row.AnswerGenerationMS, a.AnswerGenerationMS) && reflect.DeepEqual(row.DispatchStarted, a.DispatchStarted) && reflect.DeepEqual(row.ResponseModel, a.ResponseModel) && reflect.DeepEqual(CompletionUsage{PromptTokens: row.PromptTokens, CachedTokens: row.CachedTokens, OutputTokens: row.OutputTokens, ReasoningTokens: row.ReasoningTokens, State: row.UsageState}, a.Usage)
		if same {
			return row.StartedAtMS, nil
		}
		return 0, storeErr(CodeCompletionConflict, "attempt terminal metadata conflicts")
	}
	_, e = tx.ExecContext(ctx, `UPDATE request_attempts SET finished_at_ms=?,ttft_ms=?,upstream_status=?,status=?,error_code=?,downstream_commit_state=?,prompt_tokens=?,cached_tokens=?,output_tokens=?,usage_state=?,dispatch_started=?,response_model=?,reasoning_tokens=?,first_text_at_ms=?,answer_generation_ms=? WHERE request_id=? AND attempt_no=? AND status='inflight'`, a.FinishedAtMS, a.TTFTMS, a.UpstreamStatus, a.Status, a.ErrorCode, a.CommitState, a.Usage.PromptTokens, a.Usage.CachedTokens, a.Usage.OutputTokens, a.Usage.State, hotBoolValue(a.DispatchStarted), responseModelValue(a.ResponseModel), a.Usage.ReasoningTokens, a.FirstTextAtMS, a.AnswerGenerationMS, a.RequestID, a.Number)
	if e != nil {
		return row.StartedAtMS, hotWriteError(e)
	}
	// A terminal attempt whose stamped interval was already closed by a sample
	// is added exactly once here, because the sample transaction may have
	// committed just before this attempt became visible.
	if e := attachQuotaTerminalTx(ctx, tx, a.RequestID, a.Number); e != nil {
		return row.StartedAtMS, e
	}
	return row.StartedAtMS, nil
}
func (s *Store) FinishAttempt(ctx context.Context, a AttemptOutcome) error {
	defer s.observeOperationSince(OperationFinishAttempt, time.Now())
	if e := validateAttemptOutcome(a); e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return hotWriteError(e)
	}
	defer tx.Rollback()
	started, e := finishAttemptTx(ctx, tx, a)
	if e != nil {
		return e
	}
	fence := s.beginSnapshotUsageWrite(ctx, started)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	fence.commit()
	return nil
}
func (s *Store) RecordFailoverSkip(ctx context.Context, id, provider, reason string, retryAtMS *int64) error {
	return s.recordFailoverSkip(ctx, id, provider, "", reason, retryAtMS)
}

// RecordTargetFailoverSkip records one instance-target skip whose provider
// alone does not identify it (image capability or runtime image refusal). The
// per-request deduplication key is provider+model, so a same-provider
// image-capable model is never hidden by a text-only sibling.
func (s *Store) RecordTargetFailoverSkip(ctx context.Context, id, provider, model, reason string, retryAtMS *int64) error {
	return s.recordFailoverSkip(ctx, id, provider, model, reason, retryAtMS)
}

func (s *Store) recordFailoverSkip(ctx context.Context, id, provider, model, reason string, retryAtMS *int64) error {
	if !validHex(id, 32) || !configuredIDRE.MatchString(provider) || !validFailoverSkipReason(reason) || retryAtMS != nil && *retryAtMS < 0 ||
		isImageSkipReason(reason) != (model != "") || model != "" && !configuredIDRE.MatchString(model) {
		return storeErr(CodeInvalidInput, "skip metadata invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return hotWriteError(e)
	}
	defer tx.Rollback()
	r, e := loadTurnRequest(ctx, tx, id)
	if e != nil {
		return e
	}
	if r.Status != "inflight" {
		return storeErr(CodeCompletionConflict, "request is terminal")
	}
	var skips []FailoverSkip
	if r.FailoverSkips == "" {
		r.FailoverSkips = "[]"
	}
	json.Unmarshal([]byte(r.FailoverSkips), &skips)
	for _, s := range skips {
		if s.Provider == provider && s.Model == model {
			return nil
		}
	}
	if len(skips) >= MaxFailoverSkips {
		return ErrSkipLimit
	}
	skips = append(skips, FailoverSkip{Provider: provider, Model: model, Reason: reason, RetryAtMS: retryAtMS})
	raw, _ := json.Marshal(skips)
	if !validFailoverSkips(string(raw)) {
		return storeErr(CodeInvalidInput, "skip limit exceeded")
	}
	_, e = tx.ExecContext(ctx, "UPDATE request_records SET failover_skips=? WHERE request_id=?", string(raw), id)
	if e != nil {
		return hotWriteError(e)
	}
	fence := s.beginSnapshotUsageWrite(ctx, r.StartedAtMS)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	fence.commit()
	return nil
}
func (s *Store) FinalizeFailover(ctx context.Context, f FailoverFinalization) (BindingResult, error) {
	var result BindingResult
	c := f.Completion
	if e := validateCompletion(c); e != nil {
		return result, e
	}
	if !validFailoverState(f.State) || f.State == "none" || f.State == "attempting" || f.EffectiveProvider != nil && !configuredIDRE.MatchString(*f.EffectiveProvider) || f.EffectiveUpstream != nil && !validUpstreamModel(*f.EffectiveUpstream) || (f.EffectiveProvider == nil) != (f.EffectiveUpstream == nil) {
		return result, storeErr(CodeInvalidInput, "final metadata invalid")
	}
	if f.FinalAttempt != nil {
		if e := validateAttemptOutcome(*f.FinalAttempt); e != nil {
			return result, e
		}
		if f.FinalAttempt.RequestID != c.RequestID {
			return result, storeErr(CodeInvalidInput, "final request differs")
		}
	}
	plan, e := normalizeAllocationFinalization(f.Allocation)
	if e != nil {
		return result, e
	}
	record := f.AllocationRecord
	if record != nil {
		normalized, err := normalizeAllocationRecord(*record)
		if err != nil {
			return result, err
		}
		if normalized.Scope != "allocation" {
			return result, storeErr(CodeInvalidInput, "allocation terminal observation scope invalid")
		}
		record = &normalized
	}
	raw, _ := json.Marshal(f)
	hash := sha256.Sum256(raw)
	digest := hex.EncodeToString(hash[:])
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	// Completion-queue finalization runs this under the worker's
	// shutdown-cancelled context.
	tx, end, e := s.beginJoinedTx(ctx)
	if e != nil {
		return result, hotWriteError(e)
	}
	defer end()
	r, e := loadTurnRequest(ctx, tx, c.RequestID)
	if e != nil {
		return result, e
	}
	if r.Status != "inflight" && (r.FinalizationHash == nil || *r.FinalizationHash != digest) {
		return result, storeErr(CodeCompletionConflict, "logical terminal metadata conflicts")
	}
	durableAllocation, e := loadAllocationRecordRow(ctx, tx, c.RequestID)
	if e != nil {
		return result, e
	}
	protected := durableAllocation != nil || record != nil || f.Allocation != nil
	// The real final attempt owns the successful local model, including on an
	// idempotent retry. An allocation node binding and its identity stay
	// unchanged; only the legacy flat binding may use the instance model.
	finalModel := ""
	if r.AttemptCount > 0 {
		last, err := finalAttemptTx(ctx, tx, c.RequestID, r.AttemptCount)
		if err != nil {
			return result, err
		}
		finalModel = last.Model
	}
	if f.EffectiveProvider != nil && finalModel == "" {
		return result, storeErr(CodeCompletionConflict, "effective target lacks a final attempt")
	}
	targetRejected := durableAllocation != nil && durableAllocation.State == "invalidated"
	applied := false
	fencedStarts := []int64{r.StartedAtMS}
	var confirmedPath *AllocationPath
	if r.Status != "inflight" {
		result.AlreadyFinalized = true
		// An equal retry writes no metadata again. It may only publish the
		// confirmed target when the durable binding already reflects this
		// digest; a skipped CAS must stay non-owning.
		applied = f.Allocation == nil && !targetRejected
		if !targetRejected && f.Allocation != nil && allocationFinalizationWins(c, f) {
			applied, e = allocationFinalizationApplied(ctx, tx, r, c.RequestID, *plan, f)
			if e != nil {
				return result, e
			}
		}
	} else {
		if protected && allocationTerminalSuccess(c, f) && f.EffectiveProvider != nil {
			allowed, err := allocationTargetAllowedTx(ctx, tx, f)
			if err != nil {
				return result, err
			}
			targetRejected = targetRejected || !allowed
		}
		if targetRejected {
			// Hash the original input above; only this transaction's effective
			// move/observation is downgraded, never the caller's retry payload.
			f.MoveBinding = false
			record, e = invalidatedAllocationRecord(record, durableAllocation)
			if e != nil {
				return result, e
			}
		}
		finalStatus := ""
		if f.FinalAttempt != nil {
			if f.FinalAttempt.Number != r.AttemptCount {
				return result, storeErr(CodeCompletionConflict, "final attempt differs")
			}
			finalStatus = f.FinalAttempt.Status
			if finalStart, e := finishAttemptTx(ctx, tx, *f.FinalAttempt); e != nil {
				return result, e
			} else {
				fencedStarts = append(fencedStarts, finalStart)
			}
		} else if r.AttemptCount != 0 {
			// A retry may arrive after the attempt row was already finished:
			// the stored result is authoritative, never the parent model.
			last, e := finalAttemptTx(ctx, tx, c.RequestID, r.AttemptCount)
			if e != nil {
				return result, e
			}
			if last.Status == "inflight" {
				return result, storeErr(CodeCompletionConflict, "final attempt required")
			}
			finalStatus = last.Status
		}
		if f.EffectiveProvider != nil {
			if c.Status != "completed" || finalStatus != "completed" {
				return result, storeErr(CodeInvalidInput, "effective target requires success")
			}
			last, e := finalAttemptTx(ctx, tx, c.RequestID, r.AttemptCount)
			if e != nil {
				return result, e
			}
			if last.Provider != *f.EffectiveProvider || last.UpstreamModel != *f.EffectiveUpstream {
				return result, storeErr(CodeCompletionConflict, "effective target differs")
			}
		}
		_, e = tx.ExecContext(ctx, finishRequestSQL, c.DispatchAtMS, c.FirstByteAtMS, c.FinishedAtMS, c.DurationMS, c.TTFTMS, c.Status, c.UpstreamStatus, c.ErrorCode, c.CommitState, c.Usage.PromptTokens, c.Usage.CachedTokens, c.Usage.OutputTokens, c.Usage.State, hotBoolValue(c.DispatchStarted), responseModelValue(c.ResponseModel), c.Usage.ReasoningTokens, c.FirstTextAtMS, c.AnswerGenerationMS, c.RequestID)
		if e != nil {
			return result, hotWriteError(e)
		}
		_, e = tx.ExecContext(ctx, "UPDATE request_records SET effective_provider=?,effective_upstream=?,failover_state=?,finalization_hash=? WHERE request_id=?", f.EffectiveProvider, f.EffectiveUpstream, f.State, digest, c.RequestID)
		if e != nil {
			return result, hotWriteError(e)
		}
		switch {
		case !f.MoveBinding || f.EffectiveProvider == nil || c.Status != "completed":
			// The existing MoveBinding exception already declined the move.
		case f.Allocation == nil:
			// Legacy provider/model rebind stays exactly as it was.
			res, e := tx.ExecContext(ctx, "UPDATE session_bindings SET provider_id=?,model_id=?,last_activity_at_ms=MAX(last_activity_at_ms,?) WHERE session_hash=? AND endpoint_id=? AND head_request_id=?", *f.EffectiveProvider, finalModel, r.StartedAtMS, r.SessionHash, r.EndpointID, c.RequestID)
			if e != nil {
				return result, hotWriteError(e)
			}
			n, e := res.RowsAffected()
			if e != nil {
				return result, hotWriteError(e)
			}
			result.Moved = n == 1
		default:
			// A node rebind is only valid on a relay-completed final attempt
			// with no relay error. A losing head/revision/epoch CAS still keeps
			// the real terminal and attempt evidence but publishes neither the
			// proposed binding nor an optimistic path.
			if allocationFinalizationWins(c, f) {
				path, ok, e := applyAllocationFinalization(ctx, tx, r, c.RequestID, *plan, f)
				if e != nil {
					return result, e
				}
				applied = ok
				if ok {
					confirmedPath = &path
					result.Moved = true
				}
			}
		}
		// A winning legacy provider/model move can leave an allocation
		// continuation that no longer applies when the success itself came from
		// an outer send that left the allocation subtree. The decisive evidence
		// is the durable winning attempt's own scope/path, not the request-level
		// scope, the effective provider or a nil payload. An applied node rebind
		// keeps the confirmed path and continuation it just wrote, a lost CAS or
		// stale head never reaches here, and node bindings stay untouched.
		var legacyWin bool
		if f.Allocation == nil && result.Moved && allocationTerminalSuccess(c, f) {
			evidence, err := loadAllocationWinningEvidence(ctx, tx, c.RequestID, f.FinalAttempt.Number)
			if err != nil {
				return result, err
			}
			legacyWin = evidence.legacy
		}
		if legacyWin {
			if e = clearLegacyContinuationTx(ctx, tx, r, c.RequestID); e != nil {
				return result, e
			}
		}
		if record != nil {
			prepared, e := prepareTerminalAllocationRecord(ctx, tx, c.RequestID, record, confirmedPath, legacyWin)
			if e != nil {
				return result, e
			}
			if e = writeAllocationRecordTx(ctx, tx, c.RequestID, *prepared, true); e != nil {
				return result, e
			}
		}
	}
	binding, e := loadTurnBinding(ctx, tx, r.SessionHash, r.EndpointID)
	if e == nil {
		var head sql.NullString
		if e := tx.QueryRowContext(ctx, "SELECT head_request_id FROM session_bindings WHERE session_hash=? AND endpoint_id=?", r.SessionHash, r.EndpointID).Scan(&head); e != nil {
			return result, hotWriteError(e)
		}
		result.Owner = head.Valid && head.String == c.RequestID
		if f.EffectiveProvider != nil {
			result.Owner = result.Owner && binding.ProviderID == *f.EffectiveProvider && binding.ModelID == finalModel
		}
		result.Owner = result.Owner && !targetRejected && allocationOwnerAllowed(f, applied)
	} else if !storeCode(e, CodeBindingNotFound) {
		return result, e
	}
	fence := s.beginSnapshotUsageWrite(ctx, fencedStarts...)
	defer fence.rollback()
	if e = tx.Commit(); e != nil {
		return BindingResult{}, hotWriteError(e)
	}
	fence.commit()
	return result, nil
}
func storeCode(e error, code string) bool { v, ok := e.(*Error); return ok && v.Code == code }
