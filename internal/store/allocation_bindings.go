package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"sluice/internal/jsonstrict"
	"sluice/internal/routepolicy"

	"modernc.org/sqlite"
)

// ErrAllocationConflict reports that a caller's durable allocation state no
// longer matches its frozen decision. The session must re-read the state; the
// store never falls back to a new random selection.
var ErrAllocationConflict = errors.New("allocation binding conflict")

// AllocationDecision is one frozen direct-member selection for an allocation
// group, together with the durable versions the transaction must still see.
// ExpectedRevision=0 only means the key must not exist yet.
type AllocationDecision struct {
	GroupID          string
	Member           AllocationMember
	RuleEpoch        int64
	ExpectedRevision int64
}

// AllocationState is the durable allocation view for one session and route.
// Absent rows stay explicitly empty; a provider/model continuation is not used
// to invent node bindings.
type AllocationState struct {
	HeadRequestID *string
	Bindings      []AllocationStep
	Continuation  *AllocationPath
}

// AllocationTurnStart is one admission-time allocation write: the normal turn
// metadata, the expected session head, every selected direct member, the actual
// nested path, and the optional observation snapshot written in the same
// transaction.
type AllocationTurnStart struct {
	Turn         TurnStartInput
	ExpectedHead *string
	Decisions    []AllocationDecision
	Path         AllocationPath
	Observation  *AllocationRecord
}

// AllocationCommit is the path confirmed by the transaction that actually won
// the head/revision/epoch CAS.
type AllocationCommit struct {
	Path AllocationPath
}

func allocationConflict(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrAllocationConflict, fmt.Sprintf(format, args...))
}

// allocationWriteError turns an atomic SQLite CAS loss into the stable conflict
// signal. A unique/busy write never leaves a half decision; every other failure
// keeps its existing store classification.
func allocationWriteError(err error) error {
	if err == nil {
		return nil
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		// Busy/locked means another writer won or is committing; a duplicate
		// key or vanished parent means the same key changed under us. Both are
		// CAS losses. CHECK/NOT NULL failures stay storage errors, not conflicts.
		switch se.Code() & 0xff {
		case 5, 6:
			return ErrAllocationConflict
		}
		switch se.Code() {
		case 1555, 2067, 787, 2575:
			return ErrAllocationConflict
		}
	}
	return hotWriteError(err)
}

type allocationSessionRow struct {
	head     *string
	provider string
	model    string
}

func loadAllocationSession(ctx context.Context, q allocationQueryer, hash, endpoint string) (allocationSessionRow, bool, error) {
	var head sql.NullString
	var row allocationSessionRow
	err := q.QueryRowContext(ctx, `SELECT head_request_id,provider_id,model_id FROM session_bindings WHERE session_hash=? AND endpoint_id=?`, hash, endpoint).
		Scan(&head, &row.provider, &row.model)
	if errors.Is(err, sql.ErrNoRows) {
		return allocationSessionRow{}, false, nil
	}
	if err != nil {
		return allocationSessionRow{}, false, hotWriteError(err)
	}
	if head.Valid {
		if !validHex(head.String, 32) {
			return allocationSessionRow{}, false, storeErr(CodeSchemaMalformed, "allocation session head invalid")
		}
		value := head.String
		row.head = &value
	}
	if !configuredIDRE.MatchString(row.provider) || !configuredIDRE.MatchString(row.model) {
		return allocationSessionRow{}, false, storeErr(CodeSchemaMalformed, "allocation session binding invalid")
	}
	return row, true, nil
}

func normalizeAllocationDecisions(in AllocationTurnStart) ([]AllocationDecision, error) {
	if len(in.Decisions) < 1 || len(in.Decisions) > routepolicy.MaxDepth {
		return nil, storeErr(CodeInvalidInput, "allocation decisions invalid")
	}
	seen := make(map[string]bool, len(in.Decisions))
	out := make([]AllocationDecision, 0, len(in.Decisions))
	for _, decision := range in.Decisions {
		if seen[decision.GroupID] || !configuredIDRE.MatchString(decision.GroupID) ||
			(decision.Member.Kind != "provider" && decision.Member.Kind != "group") ||
			!configuredIDRE.MatchString(decision.Member.ID) || decision.RuleEpoch < 1 ||
			decision.ExpectedRevision < 0 || decision.ExpectedRevision == math.MaxInt64 {
			return nil, storeErr(CodeInvalidInput, "allocation decisions invalid")
		}
		seen[decision.GroupID] = true
		out = append(out, decision)
	}
	return out, nil
}

// normalizeAllocationTurnPath validates the frozen source and direct-member
// selection before the transaction. Rule epochs and binding revisions are
// stamped from the CAS result, not trusted from the caller.
func normalizeAllocationTurnPath(path AllocationPath, decisions map[string]AllocationDecision) (AllocationPath, error) {
	invalid := func() (AllocationPath, error) {
		return AllocationPath{}, storeErr(CodeInvalidInput, "allocation path invalid")
	}
	if len(path.Source) < 1 || len(path.Source) > 1+2*routepolicy.MaxDepth {
		return invalid()
	}
	out := AllocationPath{Source: make([]routepolicy.Step, len(path.Source))}
	for i, step := range path.Source {
		if !validAllocationStep(step) {
			return invalid()
		}
		out.Source[i] = step
	}
	if len(path.Nodes) < 1 || len(path.Nodes) > maxAllocationPathInputNodes {
		return invalid()
	}
	seen := make(map[string]bool, len(path.Nodes))
	for _, node := range path.Nodes {
		if len(node.NodeKey) < 1 || len(node.NodeKey) > maxAllocationNodeKeyBytes || !validAllocationNodeKey(node.NodeKey) ||
			!configuredIDRE.MatchString(node.GroupID) || node.RuleEpoch < 0 || node.BindingRevision < 0 {
			return invalid()
		}
		decision, ok := decisions[node.GroupID]
		if !ok || node.Member != decision.Member {
			return invalid()
		}
		if seen[node.GroupID] {
			continue
		}
		seen[node.GroupID] = true
		out.Nodes = append(out.Nodes, AllocationStep{
			NodeKey: node.NodeKey,
			GroupID: node.GroupID,
			Member:  node.Member,
		})
	}
	if len(out.Nodes) < 1 || len(out.Nodes) > routepolicy.MaxDepth || len(seen) != len(decisions) {
		return invalid()
	}
	return out, nil
}

func checkAllocationRuleEpochs(ctx context.Context, q allocationQueryer, endpoint string, decisions []AllocationDecision) error {
	for _, decision := range decisions {
		var epoch int64
		err := q.QueryRowContext(ctx, `SELECT epoch FROM allocation_rule_epochs WHERE endpoint_id=? AND group_id=?`, endpoint, decision.GroupID).Scan(&epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return allocationConflict("allocation rule epoch for %s is missing", decision.GroupID)
		}
		if err != nil {
			return hotWriteError(err)
		}
		if epoch < 1 {
			return storeErr(CodeSchemaMalformed, "allocation rule epoch invalid")
		}
		if epoch != decision.RuleEpoch {
			return allocationConflict("allocation rule epoch for %s changed", decision.GroupID)
		}
	}
	return nil
}

func checkAllocationBindingRevisions(ctx context.Context, q allocationQueryer, hash, endpoint string, decisions []AllocationDecision) error {
	for _, decision := range decisions {
		var revision int64
		err := q.QueryRowContext(ctx, `SELECT revision FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id=?`, hash, endpoint, decision.GroupID).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			if decision.ExpectedRevision != 0 {
				return allocationConflict("allocation binding for %s disappeared", decision.GroupID)
			}
			continue
		}
		if err != nil {
			return hotWriteError(err)
		}
		if revision < 1 {
			return storeErr(CodeSchemaMalformed, "allocation binding revision invalid")
		}
		if decision.ExpectedRevision == 0 || revision != decision.ExpectedRevision {
			return allocationConflict("allocation binding for %s changed", decision.GroupID)
		}
	}
	return nil
}

func allocationHeadArg(head *string) any {
	if head == nil {
		return nil
	}
	return *head
}

func writeAllocationHeadTx(ctx context.Context, tx *sql.Tx, in TurnStartInput, session allocationSessionRow, exists bool) error {
	if !exists {
		_, err := tx.ExecContext(ctx, `INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms,model_id,head_request_id) VALUES(?,?,?,?,?,?,?)`,
			in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.Binding.CreatedAtMS, in.Binding.LastActivityAtMS, in.Binding.ModelID, in.RequestID)
		if err != nil {
			return allocationWriteError(err)
		}
		return nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE session_bindings SET provider_id=?,model_id=?,head_request_id=?,last_activity_at_ms=MAX(last_activity_at_ms,?) WHERE session_hash=? AND endpoint_id=? AND head_request_id IS ?`,
		in.Binding.ProviderID, in.Binding.ModelID, in.RequestID, in.Binding.LastActivityAtMS, in.Binding.SessionHash, in.Binding.EndpointID, allocationHeadArg(session.head))
	if err != nil {
		return allocationWriteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return hotWriteError(err)
	}
	if n != 1 {
		return allocationConflict("session head changed")
	}
	return nil
}

func writeAllocationBindingTx(ctx context.Context, tx *sql.Tx, hash, endpoint string, decision AllocationDecision) error {
	if decision.ExpectedRevision == 0 {
		_, err := tx.ExecContext(ctx, `INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,?,?,?,?,1)`,
			hash, endpoint, decision.GroupID, decision.Member.Kind, decision.Member.ID, decision.RuleEpoch)
		if err != nil {
			return allocationWriteError(err)
		}
		return nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE allocation_bindings SET member_kind=?,member_id=?,rule_epoch=?,revision=? WHERE session_hash=? AND endpoint_id=? AND group_id=? AND revision=?`,
		decision.Member.Kind, decision.Member.ID, decision.RuleEpoch, decision.ExpectedRevision+1, hash, endpoint, decision.GroupID, decision.ExpectedRevision)
	if err != nil {
		return allocationWriteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return hotWriteError(err)
	}
	if n != 1 {
		return allocationConflict("allocation binding for %s changed", decision.GroupID)
	}
	return nil
}

func allocationPathJSON(path AllocationPath) (string, error) {
	raw, err := json.Marshal(path)
	if err != nil || len(raw) > maxAllocationRecordBytes {
		return "", storeErr(CodeInvalidInput, "allocation path invalid")
	}
	return string(raw), nil
}

func writeAllocationContinuationTx(ctx context.Context, tx *sql.Tx, in TurnStartInput, path AllocationPath) error {
	raw, err := allocationPathJSON(path)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO allocation_continuations(session_hash,endpoint_id,provider_id,model_id,head_request_id,path_json) VALUES(?,?,?,?,?,?) ON CONFLICT(session_hash,endpoint_id) DO UPDATE SET provider_id=excluded.provider_id,model_id=excluded.model_id,head_request_id=excluded.head_request_id,path_json=excluded.path_json`,
		in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.Binding.ModelID, in.RequestID, raw)
	if err != nil {
		return allocationWriteError(err)
	}
	return nil
}

func (s *Store) StartAllocationTurn(ctx context.Context, in AllocationTurnStart) (AllocationCommit, error) {
	if err := validateTurnStartInput(in.Turn); err != nil {
		return AllocationCommit{}, err
	}
	if in.ExpectedHead != nil && !validHex(*in.ExpectedHead, 32) {
		return AllocationCommit{}, storeErr(CodeInvalidInput, "expected allocation head invalid")
	}
	decisions, err := normalizeAllocationDecisions(in)
	if err != nil {
		return AllocationCommit{}, err
	}
	decisionByGroup := make(map[string]AllocationDecision, len(decisions))
	for _, decision := range decisions {
		decisionByGroup[decision.GroupID] = decision
	}
	path, err := normalizeAllocationTurnPath(in.Path, decisionByGroup)
	if err != nil {
		return AllocationCommit{}, err
	}
	var observation *AllocationRecord
	if in.Observation != nil {
		candidate := *in.Observation
		if candidate.Scope != "allocation" {
			return AllocationCommit{}, storeErr(CodeInvalidInput, "allocation observation scope invalid")
		}
		// The transaction's CAS result is the only confirmed path; the caller's
		// provisional path is not trusted.
		candidate.Path = nil
		normalized, err := normalizeAllocationRecord(candidate)
		if err != nil {
			return AllocationCommit{}, err
		}
		observation = &normalized
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AllocationCommit{}, allocationWriteError(err)
	}
	defer tx.Rollback()
	publication, err := loadAllocationPublication(ctx, tx)
	if err != nil {
		return AllocationCommit{}, err
	}
	if publication.hasPending() {
		return AllocationCommit{}, allocationConflict("allocation publication is pending")
	}
	if !publication.active.Valid {
		return AllocationCommit{}, allocationConflict("allocation rules are not published")
	}
	session, exists, err := loadAllocationSession(ctx, tx, in.Turn.Binding.SessionHash, in.Turn.Binding.EndpointID)
	if err != nil {
		return AllocationCommit{}, err
	}
	if in.ExpectedHead == nil {
		if session.head != nil {
			return AllocationCommit{}, allocationConflict("session head exists")
		}
	} else if session.head == nil || *session.head != *in.ExpectedHead {
		return AllocationCommit{}, allocationConflict("session head changed")
	}
	if err := checkAllocationRuleEpochs(ctx, tx, in.Turn.Binding.EndpointID, decisions); err != nil {
		return AllocationCommit{}, err
	}
	if err := checkAllocationBindingRevisions(ctx, tx, in.Turn.Binding.SessionHash, in.Turn.Binding.EndpointID, decisions); err != nil {
		return AllocationCommit{}, err
	}
	if !exists {
		if err := enforceTurnCapacity(ctx, tx, in.Turn.StartedAtMS); err != nil {
			return AllocationCommit{}, err
		}
	}
	if err := writeAllocationHeadTx(ctx, tx, in.Turn, session, exists); err != nil {
		return AllocationCommit{}, err
	}
	if err := writeTurnRequestTx(ctx, tx, in.Turn); err != nil {
		return AllocationCommit{}, err
	}

	confirmed := AllocationPath{Source: path.Source, Nodes: make([]AllocationStep, len(path.Nodes))}
	for i, node := range path.Nodes {
		decision := decisionByGroup[node.GroupID]
		if err := writeAllocationBindingTx(ctx, tx, in.Turn.Binding.SessionHash, in.Turn.Binding.EndpointID, decision); err != nil {
			return AllocationCommit{}, err
		}
		revision := int64(1)
		if decision.ExpectedRevision > 0 {
			revision = decision.ExpectedRevision + 1
		}
		node.RuleEpoch = decision.RuleEpoch
		node.BindingRevision = revision
		confirmed.Nodes[i] = node
	}
	confirmed, err = normalizeAllocationPath(confirmed)
	if err != nil {
		return AllocationCommit{}, err
	}
	if err := writeAllocationContinuationTx(ctx, tx, in.Turn, confirmed); err != nil {
		return AllocationCommit{}, err
	}
	if observation != nil {
		confirmedCopy := confirmed
		observation.Path = &confirmedCopy
		if err := writeAllocationRecordTx(ctx, tx, in.Turn.RequestID, *observation, false); err != nil {
			return AllocationCommit{}, err
		}
	}
	fence := s.beginSnapshotUsageWrite(ctx, in.Turn.StartedAtMS)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return AllocationCommit{}, allocationWriteError(err)
	}
	fence.commit()
	return AllocationCommit{Path: confirmed}, nil
}

func (s *Store) LoadAllocationState(ctx context.Context, hash, endpoint string) (AllocationState, error) {
	if !validHex(hash, 64) || !configuredIDRE.MatchString(endpoint) {
		return AllocationState{}, storeErr(CodeInvalidInput, "allocation state key invalid")
	}
	if s.readDB == nil {
		return AllocationState{}, storeErr(CodeOpenFailed, "store has no dedicated read pool")
	}
	// Read the committed snapshot through the dedicated read-only pool. Using
	// the writer pool here would begin an IMMEDIATE transaction and contend with
	// an active turn; the read-only pool has no _txlock and cannot take a write
	// lock. One transaction still keeps head, bindings and continuation in one
	// consistent snapshot.
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return AllocationState{}, storeErr(CodeSnapshotTimeout, "allocation state unavailable")
	}
	defer tx.Rollback()
	session, exists, err := loadAllocationSession(ctx, tx, hash, endpoint)
	if err != nil {
		return AllocationState{}, err
	}
	var state AllocationState
	state.HeadRequestID = session.head

	rows, err := tx.QueryContext(ctx, `SELECT group_id,member_kind,member_id,rule_epoch,revision FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? ORDER BY group_id`, hash, endpoint)
	if err != nil {
		return AllocationState{}, hotWriteError(err)
	}
	for rows.Next() {
		var binding AllocationStep
		if err := rows.Scan(&binding.GroupID, &binding.Member.Kind, &binding.Member.ID, &binding.RuleEpoch, &binding.BindingRevision); err != nil {
			rows.Close()
			return AllocationState{}, hotWriteError(err)
		}
		if !configuredIDRE.MatchString(binding.GroupID) ||
			(binding.Member.Kind != "provider" && binding.Member.Kind != "group") ||
			!configuredIDRE.MatchString(binding.Member.ID) || binding.RuleEpoch < 1 || binding.BindingRevision < 1 {
			rows.Close()
			return AllocationState{}, storeErr(CodeSchemaMalformed, "allocation binding row invalid")
		}
		// The table stores the stable group identity, not a source-position key;
		// NodeKey belongs to the continuation path and is not fabricated here.
		state.Bindings = append(state.Bindings, binding)
	}
	err, closeErr := rows.Err(), rows.Close()
	if err != nil || closeErr != nil {
		return AllocationState{}, hotWriteError(allocationFirstError(err, closeErr))
	}
	if len(state.Bindings) == 0 {
		state.Bindings = nil
	}

	if !exists {
		return state, nil
	}
	var provider, model, head, raw string
	err = tx.QueryRowContext(ctx, `SELECT provider_id,model_id,head_request_id,path_json FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`, hash, endpoint).
		Scan(&provider, &model, &head, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return AllocationState{}, hotWriteError(err)
	}
	if !configuredIDRE.MatchString(provider) || !configuredIDRE.MatchString(model) || !validHex(head, 32) ||
		session.head == nil || *session.head != head || session.provider != provider || session.model != model {
		return AllocationState{}, storeErr(CodeSchemaMalformed, "allocation continuation differs from the session binding")
	}
	path, err := decodeAllocationContinuation(raw)
	if err != nil {
		return AllocationState{}, err
	}
	state.Continuation = &path
	return state, nil
}

func allocationFirstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func decodeAllocationContinuation(raw string) (AllocationPath, error) {
	if len(raw) > maxAllocationRecordBytes || jsonstrict.CheckNoDuplicateKeys([]byte(raw)) != nil ||
		!validAllocationContinuationJSON([]byte(raw)) {
		return AllocationPath{}, storeErr(CodeSchemaMalformed, "allocation continuation invalid")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var path AllocationPath
	if err := dec.Decode(&path); err != nil {
		return AllocationPath{}, storeErr(CodeSchemaMalformed, "allocation continuation invalid")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return AllocationPath{}, storeErr(CodeSchemaMalformed, "allocation continuation invalid")
	}
	normalized, err := normalizeAllocationPath(path)
	if err != nil {
		return AllocationPath{}, storeErr(CodeSchemaMalformed, "allocation continuation invalid")
	}
	return normalized, nil
}

// validAllocationContinuationJSON requires the exact canonical field names of
// allocationPathJSON at every nesting level. encoding/json matches field names
// case-insensitively and with Unicode folding, so the duplicate-key scan alone
// would let "NODES", "MEMBER" or "\u017fource" silently replace a canonical
// field. Stored path_json is internal evidence; an alias must fail closed
// rather than select a different durable member.
func validAllocationContinuationJSON(raw []byte) bool {
	root, ok := exactAllocationJSONObject(raw, []string{"source", "nodes"}, nil)
	if !ok {
		return false
	}
	source, ok := exactAllocationJSONArray(root["source"])
	if !ok {
		return false
	}
	for _, step := range source {
		if _, ok := exactAllocationJSONObject(step, []string{"kind", "index"}, []string{"id"}); !ok {
			return false
		}
	}
	nodes, ok := exactAllocationJSONArray(root["nodes"])
	if !ok {
		return false
	}
	for _, step := range nodes {
		node, ok := exactAllocationJSONObject(step,
			[]string{"node_key", "group_id", "member", "rule_epoch", "binding_revision"}, nil)
		if !ok {
			return false
		}
		if _, ok := exactAllocationJSONObject(node["member"], []string{"kind", "id"}, nil); !ok {
			return false
		}
	}
	return true
}

func exactAllocationJSONObject(raw json.RawMessage, required, optional []string) (map[string]json.RawMessage, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, false
	}
	for _, key := range required {
		if _, ok := object[key]; !ok {
			return nil, false
		}
	}
	for key := range object {
		if !allocationJSONField(required, key) && !allocationJSONField(optional, key) {
			return nil, false
		}
	}
	return object, true
}

func exactAllocationJSONArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return nil, false
	}
	return items, true
}

func allocationJSONField(fields []string, key string) bool {
	for _, field := range fields {
		if field == key {
			return true
		}
	}
	return false
}

func (s *Store) RecordAllocationLocalEnd(ctx context.Context, in TurnStartInput, c Completion, observation *AllocationRecord) error {
	if err := validateTurnStartInput(in); err != nil {
		return err
	}
	if err := validateCompletion(c); err != nil {
		return err
	}
	if c.RequestID != in.RequestID {
		return storeErr(CodeCompletionInvalid, "local end request differs")
	}
	if c.Status != "cancelled" && c.Status != "failed" {
		return storeErr(CodeCompletionInvalid, "local end requires a failure or cancellation")
	}
	if c.DispatchStarted == nil || *c.DispatchStarted || c.CommitState != "no" ||
		c.DispatchAtMS != nil || c.FirstByteAtMS != nil || c.TTFTMS != nil || c.UpstreamStatus != nil {
		return storeErr(CodeCompletionInvalid, "local end cannot claim a dispatch")
	}
	var record *AllocationRecord
	if observation != nil {
		if observation.Path != nil || len(observation.Attempts) != 0 {
			return storeErr(CodeInvalidInput, "local end cannot confirm a path or attempt")
		}
		normalized, err := normalizeAllocationRecord(*observation)
		if err != nil {
			return err
		}
		if normalized.Scope != "allocation" || normalized.State == "bound" || normalized.State == "finalize_pending" {
			return storeErr(CodeInvalidInput, "local end observation invalid")
		}
		record = &normalized
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return allocationWriteError(err)
	}
	defer tx.Rollback()
	// This request never takes a ticket: record the frozen admission metadata and
	// its terminal fact without creating or moving a session/allocation binding.
	if err := writeTurnRequestTx(ctx, tx, in); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session_bindings SET last_activity_at_ms=MAX(last_activity_at_ms,?) WHERE session_hash=? AND endpoint_id=?`, in.StartedAtMS, in.Binding.SessionHash, in.Binding.EndpointID); err != nil {
		return hotWriteError(err)
	}
	res, err := tx.ExecContext(ctx, finishRequestSQL,
		c.DispatchAtMS, c.FirstByteAtMS, c.FinishedAtMS, c.DurationMS, c.TTFTMS, c.Status, c.UpstreamStatus, c.ErrorCode, c.CommitState,
		c.Usage.PromptTokens, c.Usage.CachedTokens, c.Usage.OutputTokens, c.Usage.State, hotBoolValue(c.DispatchStarted), responseModelValue(c.ResponseModel),
		c.Usage.ReasoningTokens, c.FirstTextAtMS, c.AnswerGenerationMS, c.RequestID)
	if err != nil {
		return hotWriteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return hotWriteError(err)
	}
	if n != 1 {
		return storeErr(CodeCompletionConflict, "local end request is no longer inflight")
	}
	if record != nil {
		if err := writeAllocationRecordTx(ctx, tx, c.RequestID, *record, true); err != nil {
			return err
		}
	}
	fence := s.beginSnapshotUsageWrite(ctx, in.StartedAtMS)
	defer fence.rollback()
	if err := tx.Commit(); err != nil {
		return hotWriteError(err)
	}
	fence.commit()
	return nil
}
