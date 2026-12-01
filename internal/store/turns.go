package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sluice/internal/responsemodel"
	"regexp"
)

var configuredIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type TurnBinding struct {
	SessionHash, EndpointID, ProviderID, ModelID string
	CreatedAtMS, LastActivityAtMS                int64
}

type TurnStartInput struct {
	DecisionTrace *DecisionTrace
	// ClientSession is admission-time observation only; nil is unknown. It is
	// persisted in the same transaction as the request record.
	ClientSession                                     *ClientSession
	RequestID                                         string
	Binding                                           TurnBinding
	UpstreamModel, ConfigRevision, TurnKind, Decision string
	SelectionGeneration, StartedAtMS                  int64
}

type TurnRequestRecord struct {
	ResponseModel *responsemodel.Observation
	// ClientSession is the request-scoped logical client session. nil is
	// unknown, including every record admitted before the observation existed.
	ClientSession *ClientSession
	// DispatchStarted is the single-dispatch observation: nil is unknown, never
	// false. It is stored as nullable INTEGER 0/1 and is absent from parent rows
	// that carry attempts.
	DispatchStarted                                                                                            *bool
	ActiveProvider, EffectiveProvider, EffectiveUpstream, FinalizationHash                                     *string
	AttemptCount                                                                                               int64
	FailoverState, FailoverSkips                                                                               string
	RequestID, SessionHash, EndpointID, ProviderID, ModelID, UpstreamModel, ConfigRevision, TurnKind, Decision string
	SelectionGeneration, StartedAtMS                                                                           int64
	DispatchAtMS, FirstByteAtMS, FinishedAtMS, RecoveredAtMS, DurationMS, TTFTMS, UpstreamStatus               *int64
	Status, CommitState                                                                                        string
	ErrorCode                                                                                                  *string
	PromptTokens, CachedTokens, OutputTokens                                                                   *int64
	// Answer-TPS facts are new-record-only; nil preserves an older record.
	ReasoningTokens, FirstTextAtMS, AnswerGenerationMS *int64
	UsageState                                         *string
	// Routing-extension facts are nullable and written only by their owning
	// feature; nil keeps an older or not-applicable record.
	PatienceWaitMS, ImagesDescribed, ImagesDescribedCached              *int64
	ImageFallback, DescriberProviderID, DescriberModelID                *string
	DescriberPromptTokens, DescriberOutputTokens, DescriberMS           *int64
	CtxSystemTokens, CtxToolsTokens, CtxReadTokens, CtxToolResultTokens *int64
	CtxConversationTokens, CtxImageTokens                               *int64
}

func validTurnBinding(b TurnBinding) bool {
	return validHex(b.SessionHash, 64) && configuredIDRE.MatchString(b.EndpointID) && configuredIDRE.MatchString(b.ProviderID) && configuredIDRE.MatchString(b.ModelID) && b.CreatedAtMS >= 0 && b.LastActivityAtMS >= 0
}

func loadTurnBinding(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, hash, endpoint string) (TurnBinding, error) {
	v, err := scanHotRow(q.QueryRowContext(ctx, "SELECT "+hotProjection("session_bindings")+" FROM session_bindings WHERE session_hash=? AND endpoint_id=?", hash, endpoint), "session_bindings")
	if errors.Is(err, sql.ErrNoRows) {
		return TurnBinding{}, storeErr(CodeBindingNotFound, "no binding for this session")
	}
	if err != nil {
		return TurnBinding{}, err
	}
	return turnBindingFromValues(v), nil
}

func turnBindingFromValues(v []any) TurnBinding {
	return TurnBinding{SessionHash: v[0].(string), EndpointID: v[1].(string), ProviderID: v[2].(string), CreatedAtMS: v[3].(int64), LastActivityAtMS: v[4].(int64), ModelID: v[5].(string)}
}

func (s *Store) LoadTurnBinding(ctx context.Context, hash, endpoint string) (TurnBinding, error) {
	if !validHex(hash, 64) || !configuredIDRE.MatchString(endpoint) {
		return TurnBinding{}, storeErr(CodeInvalidInput, "binding key invalid")
	}
	return loadTurnBinding(ctx, s.db, hash, endpoint)
}

func validateTurnStartInput(in TurnStartInput) error {
	if !validHex(in.RequestID, 32) || !validTurnBinding(in.Binding) || !validUpstreamModel(in.UpstreamModel) || !validHex(in.ConfigRevision, 64) || !validHotField("turn_kind", in.TurnKind) || !validHotField("decision", in.Decision) || in.SelectionGeneration < 1 || in.StartedAtMS < 0 || !validClientSession(in.ClientSession) {
		return storeErr(CodeInvalidInput, "turn metadata invalid")
	}
	if in.DecisionTrace != nil {
		if err := validateDecision(*in.DecisionTrace); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) StartTurn(ctx context.Context, in TurnStartInput) error {
	if err := validateTurnStartInput(in); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()
	if err := s.startTurnTx(ctx, tx, in); err != nil {
		return err
	}
	// Registered before commit and finished only after it: a pre-commit
	// invalidation would let a warm read the pre-commit WAL.
	fence := s.beginSnapshotUsageWrite(ctx, in.StartedAtMS)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	fence.commit()
	return nil
}

// RecordImageAdmissionRefusal writes a terminal history row and its skips in
// one transaction. This is not an admitted turn: no binding or head is read
// or written, and no attempt row ever exists.
func (s *Store) RecordImageAdmissionRefusal(ctx context.Context, in TurnStartInput, skips []FailoverSkip, finishedAtMS int64) error {
	if err := validateTurnStartInput(in); err != nil {
		return err
	}
	raw, err := json.Marshal(skips)
	if err != nil || len(skips) == 0 || !validFailoverSkips(string(raw)) || finishedAtMS < in.StartedAtMS {
		return storeErr(CodeInvalidInput, "image refusal metadata invalid")
	}
	for _, skip := range skips {
		if !isImageSkipReason(skip.Reason) || skip.RetryAtMS != nil {
			return storeErr(CodeInvalidInput, "image refusal skip invalid")
		}
	}
	var clientSessionClient, clientSessionID any
	if in.ClientSession != nil {
		clientSessionClient, clientSessionID = in.ClientSession.Client, in.ClientSession.ID
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state,client_session_client,client_session_id,finished_at_ms,error_code,dispatch_started,failover_skips) VALUES(?,?,?,?,?,?,?,?,?,?,?,'failed','no',?,?,?,'unsupported_content',0,?)`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS, in.Binding.ModelID, clientSessionClient, clientSessionID, finishedAtMS, string(raw))
	if err != nil {
		return hotWriteError(err)
	}
	if err := insertCalendarRequestDate(ctx, tx, in.RequestID, in.StartedAtMS); err != nil {
		return err
	}
	fence := s.beginSnapshotUsageWrite(ctx, in.StartedAtMS)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	fence.commit()
	return nil
}

// StartTurnBatch admits many turns in one immediate transaction. It is the
// test-support path for bulk seeding: every input is validated before the
// transaction opens, each turn uses exactly the StartTurn write order, and any
// failure rolls the whole batch back. Production admission keeps using
// StartTurn per turn.
func (s *Store) StartTurnBatch(ctx context.Context, ins []TurnStartInput) error {
	for _, in := range ins {
		if err := validateTurnStartInput(in); err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()
	for _, in := range ins {
		if err := s.startTurnTx(ctx, tx, in); err != nil {
			return err
		}
	}
	starts := make([]int64, len(ins))
	for i, in := range ins {
		starts[i] = in.StartedAtMS
	}
	fence := s.beginSnapshotUsageWrite(ctx, starts...)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	fence.commit()
	return nil
}

func (s *Store) startTurnTx(ctx context.Context, tx *sql.Tx, in TurnStartInput) error {
	_, err := loadTurnBinding(ctx, tx, in.Binding.SessionHash, in.Binding.EndpointID)
	var se *Error
	exists := true
	if errors.As(err, &se) && se.Code == CodeBindingNotFound {
		exists = false
		if err := enforceTurnCapacity(ctx, tx, in.StartedAtMS); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	// Read the old head before moving it. A legacy admission takes no
	// allocation path, so a continuation recorded for the replaced head must
	// not survive with this new head. The exact hash/endpoint/old-head fence
	// keeps another session, endpoint, or a same-head retry untouched.
	var oldHead sql.NullString
	if exists {
		if err := tx.QueryRowContext(ctx, `SELECT head_request_id FROM session_bindings WHERE session_hash=? AND endpoint_id=?`, in.Binding.SessionHash, in.Binding.EndpointID).Scan(&oldHead); err != nil {
			return hotWriteError(err)
		}
	}
	if err := writeTurnBindingTx(ctx, tx, in); err != nil {
		return err
	}
	if exists && oldHead.Valid && oldHead.String != in.RequestID {
		if _, err := tx.ExecContext(ctx, `DELETE FROM allocation_continuations WHERE session_hash=? AND endpoint_id=? AND head_request_id=?`, in.Binding.SessionHash, in.Binding.EndpointID, oldHead.String); err != nil {
			return hotWriteError(err)
		}
	}
	return writeTurnRequestTx(ctx, tx, in)
}

func writeTurnBindingTx(ctx context.Context, tx *sql.Tx, in TurnStartInput) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms,model_id,head_request_id) VALUES(?,?,?,?,?,?,?) ON CONFLICT(session_hash,endpoint_id) DO UPDATE SET provider_id=excluded.provider_id,model_id=excluded.model_id,head_request_id=excluded.head_request_id,last_activity_at_ms=MAX(session_bindings.last_activity_at_ms,excluded.last_activity_at_ms)`, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.Binding.CreatedAtMS, in.Binding.LastActivityAtMS, in.Binding.ModelID, in.RequestID)
	return hotWriteError(err)
}

func writeTurnRequestTx(ctx context.Context, tx *sql.Tx, in TurnStartInput) error {
	var clientSessionClient, clientSessionID any
	if in.ClientSession != nil {
		clientSessionClient, clientSessionID = in.ClientSession.Client, in.ClientSession.ID
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state,client_session_client,client_session_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,'inflight','no',?,?)`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS, in.Binding.ModelID, clientSessionClient, clientSessionID)
	if err != nil {
		// Only a genuine PK/UNIQUE violation is a duplicate, not any CHECK.
		if isRequestDuplicate(err) {
			return storeErr(CodeRequestExists, "request id already recorded")
		}
		return hotWriteError(err)
	}
	if err := insertCalendarRequestDate(ctx, tx, in.RequestID, in.StartedAtMS); err != nil {
		return err
	}
	if in.DecisionTrace != nil {
		if err := insertDecision(ctx, tx, in.RequestID, *in.DecisionTrace); err != nil {
			return err
		}
	}
	return nil
}

func enforceTurnCapacity(ctx context.Context, tx *sql.Tx, nowMS int64) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_bindings`).Scan(&n); err != nil {
		return hotWriteError(err)
	}
	if n < maxBindingRows {
		return nil
	}
	if _, err := deleteOldTurnBindings(ctx, tx, nowMS); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_bindings`).Scan(&n); err != nil {
		return hotWriteError(err)
	}
	if n >= maxBindingRows {
		return storeErr(CodeBindingCapacity, "binding table is full; no old binding could be reclaimed")
	}
	return nil
}

func loadTurnRequest(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (TurnRequestRecord, error) {
	return scanTurnRequest(q.QueryRowContext(ctx, "SELECT "+hotProjection("request_records")+" FROM request_records WHERE request_id=?", id))
}

func scanTurnRequest(row rowScanner) (TurnRequestRecord, error) {
	v, err := scanHotRow(row, "request_records")
	if errors.Is(err, sql.ErrNoRows) {
		return TurnRequestRecord{}, storeErr(CodeRequestNotFound, "no request with this id")
	}
	if err != nil {
		return TurnRequestRecord{}, err
	}
	r := TurnRequestRecord{RequestID: v[0].(string), SessionHash: v[1].(string), EndpointID: v[2].(string), ProviderID: v[3].(string), UpstreamModel: v[4].(string), ConfigRevision: v[5].(string), TurnKind: v[6].(string), Decision: v[7].(string), SelectionGeneration: v[8].(int64), StartedAtMS: v[9].(int64), Status: v[16].(string), CommitState: v[19].(string)}
	r.DispatchAtMS = hotInt(v[10])
	r.FirstByteAtMS = hotInt(v[11])
	r.FinishedAtMS = hotInt(v[12])
	r.RecoveredAtMS = hotInt(v[13])
	r.DurationMS = hotInt(v[14])
	r.TTFTMS = hotInt(v[15])
	r.UpstreamStatus = hotInt(v[17])
	r.ErrorCode = hotString(v[18])
	r.PromptTokens = hotInt(v[20])
	r.CachedTokens = hotInt(v[21])
	r.OutputTokens = hotInt(v[22])
	r.UsageState = hotString(v[23])
	r.ModelID = v[24].(string)
	r.ActiveProvider = hotString(v[29])
	r.EffectiveProvider = hotString(v[25])
	r.EffectiveUpstream = hotString(v[26])
	// Migration 009 re-added failover_skips after attempt_count; migration 015
	// then reappended attempt_count at the very end. Positions below follow the
	// resulting version-15 tail.
	r.FailoverState = v[27].(string)
	if r.FailoverState == "none" {
		r.FailoverState = ""
	}
	r.FinalizationHash = hotString(v[28])
	r.DispatchStarted = hotBool(v[30])
	r.ResponseModel = responseModelFromValue(v[31])
	r.FailoverSkips = v[32].(string)
	if r.FailoverSkips == "[]" {
		r.FailoverSkips = ""
	}
	r.ReasoningTokens = hotInt(v[33])
	r.FirstTextAtMS = hotInt(v[34])
	r.AnswerGenerationMS = hotInt(v[35])
	r.ClientSession = hotClientSession(v[36], v[37])
	r.AttemptCount = v[38].(int64)
	r.PatienceWaitMS = hotInt(v[39])
	r.ImageFallback = hotString(v[40])
	r.ImagesDescribed = hotInt(v[41])
	r.ImagesDescribedCached = hotInt(v[42])
	r.DescriberProviderID = hotString(v[43])
	r.DescriberModelID = hotString(v[44])
	r.DescriberPromptTokens = hotInt(v[45])
	r.DescriberOutputTokens = hotInt(v[46])
	r.DescriberMS = hotInt(v[47])
	r.CtxSystemTokens = hotInt(v[48])
	r.CtxToolsTokens = hotInt(v[49])
	r.CtxReadTokens = hotInt(v[50])
	r.CtxToolResultTokens = hotInt(v[51])
	r.CtxConversationTokens = hotInt(v[52])
	r.CtxImageTokens = hotInt(v[53])
	return r, nil
}

// hotClientSession keeps the paired columns together. The SQL surface refuses a
// half-present pair, so any other shape stays unknown instead of inventing one.
func hotClientSession(client, id any) *ClientSession {
	c, cOK := client.(string)
	i, iOK := id.(string)
	if !cOK || !iOK {
		return nil
	}
	return &ClientSession{Client: c, ID: i}
}

func hotInt(v any) *int64 {
	if v == nil {
		return nil
	}
	n := v.(int64)
	return &n
}

// hotBool converts the persisted 0/1 observation; NULL stays unknown.
func hotBool(v any) *bool {
	if v == nil {
		return nil
	}
	b := v.(int64) == 1
	return &b
}

// hotBoolValue serializes the tri-state observation without collapsing unknown
// into a false claim. The pointer is read once so a caller-owned value can never
// change the argument mid-write.
func hotBoolValue(v *bool) any {
	if v == nil {
		return nil
	}
	if *v {
		return int64(1)
	}
	return int64(0)
}

// cloneBoolPtr detaches a tri-state observation from the caller's variable.
func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	b := *v
	return &b
}

// cloneInt64Ptr detaches a nullable numeric observation from the caller's
// variable so a queued write keeps the value it was admitted with.
func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}
func hotString(v any) *string {
	if v == nil {
		return nil
	}
	s := v.(string)
	return &s
}

func (s *Store) LoadTurnRequest(ctx context.Context, id string) (TurnRequestRecord, error) {
	if !validHex(id, 32) {
		return TurnRequestRecord{}, storeErr(CodeInvalidInput, "request id invalid")
	}
	return loadTurnRequest(ctx, s.db, id)
}
