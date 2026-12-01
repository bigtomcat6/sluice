package store

import (
	"context"
	"database/sql"
	"errors"
	"sluice/internal/responsemodel"
	"time"
)

const (
	maxBindingRows      = 10_000
	bindingCleanupBatch = 1_000
)

// Completion is terminal content-free metadata. Nil is unknown, never zero.
type Completion struct {
	retry                                                                        *finalizationWork
	RequestID                                                                    string
	FinishedAtMS, DispatchAtMS, FirstByteAtMS, RecoveredAtMS, DurationMS, TTFTMS *int64
	FirstTextAtMS, AnswerGenerationMS                                            *int64 `json:",omitempty"`
	CommitState, Status                                                          string
	UpstreamStatus                                                               *int64
	ErrorCode                                                                    *string
	Usage                                                                        CompletionUsage
	// DispatchStarted is the single-dispatch transport observation: nil unknown,
	// true the RoundTrip was invoked, false it provably was not. It is
	// omitted when unknown so the finalization digest of a pre-006 payload
	// is reproduced byte-for-byte by an equal post-upgrade retry.
	DispatchStarted *bool                      `json:",omitempty"`
	ResponseModel   *responsemodel.Observation `json:",omitempty"`
}

type CompletionUsage struct {
	PromptTokens, CachedTokens, OutputTokens *int64
	// ReasoningTokens is the provider-reported reasoning count. Nil is unknown,
	// never zero. It is omitted when unknown so a pre-011 payload digest is
	// reproduced exactly by an equal retry.
	ReasoningTokens *int64 `json:",omitempty"`
	State           *string
}

var (
	terminalStatuses = map[string]bool{"completed": true, "failed": true, "cancelled": true}
	commitStates     = map[string]bool{"no": true, "yes": true, "unknown": true}
	usageStates      = map[string]bool{"complete": true, "partial": true, "missing": true, "invalid": true}
)

type rowScanner interface{ Scan(dest ...any) error }

type completionStatements struct {
	request, finish, binding, advance *sql.Stmt
}

const finishRequestSQL = `UPDATE request_records SET
	dispatch_at_ms = ?, first_byte_at_ms = ?, finished_at_ms = ?, duration_ms = ?, ttft_ms = ?,
	status = ?, upstream_status = ?, error_code = ?, downstream_commit_state = ?,
	prompt_tokens = ?, cached_tokens = ?, output_tokens = ?, usage_state = ?, dispatch_started = ?, response_model = ?,
	reasoning_tokens = ?, first_text_at_ms = ?, answer_generation_ms = ?
 WHERE request_id = ? AND status = 'inflight'`

const advanceBindingSQL = `UPDATE session_bindings SET last_activity_at_ms = MAX(last_activity_at_ms, ?)
 WHERE session_hash = ? AND endpoint_id = ?`

func (s *Store) prepareCompletions(ctx context.Context) error {
	for _, item := range []struct {
		dest  **sql.Stmt
		query string
	}{
		{&s.completions.request, "SELECT " + hotProjection("request_records") + " FROM request_records WHERE request_id=?"},
		{&s.completions.finish, finishRequestSQL},
		{&s.completions.binding, "SELECT " + hotProjection("session_bindings") + " FROM session_bindings WHERE session_hash=? AND endpoint_id=?"},
		{&s.completions.advance, advanceBindingSQL},
	} {
		stmt, err := s.db.PrepareContext(ctx, item.query)
		if err != nil {
			return err
		}
		*item.dest = stmt
	}
	return nil
}

// Complete writes only inflight terminal metadata and MAX-advances activity with
// the frozen request start for cache TTL. It never rewrites admission metadata
// or a binding's provider/model.
func (s *Store) Complete(ctx context.Context, c Completion) error {
	defer s.observeOperationSince(OperationComplete, time.Now())
	if err := validateCompletion(c); err != nil {
		return err
	}
	// The completion worker runs this under its shutdown-cancelled context.
	tx, end, err := s.beginJoinedTx(ctx)
	if err != nil {
		return hotWriteError(err)
	}
	defer end()
	r, err := scanTurnRequest(tx.StmtContext(ctx, s.completions.request).QueryRowContext(ctx, c.RequestID))
	if err != nil {
		return err
	}
	if r.Status != "inflight" {
		return nil
	}
	res, err := tx.StmtContext(ctx, s.completions.finish).ExecContext(ctx,
		c.DispatchAtMS, c.FirstByteAtMS, c.FinishedAtMS, c.DurationMS, c.TTFTMS, c.Status, c.UpstreamStatus, c.ErrorCode, c.CommitState,
		c.Usage.PromptTokens, c.Usage.CachedTokens, c.Usage.OutputTokens, c.Usage.State, hotBoolValue(c.DispatchStarted), responseModelValue(c.ResponseModel),
		c.Usage.ReasoningTokens, c.FirstTextAtMS, c.AnswerGenerationMS, c.RequestID)
	if err != nil {
		return hotWriteError(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return storeErr(CodeCompletionConflict, "request is no longer inflight")
	}
	_, err = scanHotRow(tx.StmtContext(ctx, s.completions.binding).QueryRowContext(ctx, r.SessionHash, r.EndpointID), "session_bindings")
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.StmtContext(ctx, s.completions.advance).ExecContext(ctx, r.StartedAtMS, r.SessionHash, r.EndpointID); err != nil {
		return hotWriteError(err)
	}
	fence := s.beginSnapshotUsageWrite(ctx, r.StartedAtMS)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	fence.commit()
	return nil
}

func validateCompletion(c Completion) error {
	if !c.ResponseModel.Valid() {
		return storeErr(CodeCompletionInvalid, "response model observation invalid")
	}
	switch {
	case !validHex(c.RequestID, 32):
		return storeErr(CodeCompletionInvalid, "request id invalid")
	case !terminalStatuses[c.Status]:
		return storeErr(CodeCompletionInvalid, "status is not a normal terminal state")
	case !commitStates[c.CommitState]:
		return storeErr(CodeCompletionInvalid, "commit state is invalid")
	case c.FinishedAtMS == nil:
		return storeErr(CodeCompletionInvalid, "finished time is required for a terminal completion")
	case c.RecoveredAtMS != nil:
		return storeErr(CodeCompletionInvalid, "recovery time is recovery-owned")
	}
	nonNegative := []struct {
		name  string
		value *int64
	}{
		{"finished_at_ms", c.FinishedAtMS}, {"dispatch_at_ms", c.DispatchAtMS}, {"first_byte_at_ms", c.FirstByteAtMS},
		{"duration_ms", c.DurationMS}, {"ttft_ms", c.TTFTMS}, {"upstream_status", c.UpstreamStatus},
		{"prompt_tokens", c.Usage.PromptTokens}, {"cached_tokens", c.Usage.CachedTokens}, {"output_tokens", c.Usage.OutputTokens},
		{"reasoning_tokens", c.Usage.ReasoningTokens}, {"first_text_at_ms", c.FirstTextAtMS}, {"answer_generation_ms", c.AnswerGenerationMS},
	}
	for _, f := range nonNegative {
		if f.value != nil && *f.value < 0 {
			return storeErr(CodeCompletionInvalid, "%s must not be negative", f.name)
		}
	}
	if c.Usage.State != nil && !usageStates[*c.Usage.State] {
		return storeErr(CodeCompletionInvalid, "usage state is invalid")
	}
	if c.Usage.PromptTokens != nil && c.Usage.CachedTokens != nil && *c.Usage.CachedTokens > *c.Usage.PromptTokens {
		return storeErr(CodeCompletionInvalid, "cached tokens cannot exceed prompt tokens")
	}
	if c.ErrorCode != nil && !validErrorCode(*c.ErrorCode) {
		return storeErr(CodeCompletionInvalid, "error code must be 1..64 lowercase [a-z0-9_] characters")
	}
	return nil
}

func validErrorCode(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			continue
		}
		return false
	}
	return true
}
