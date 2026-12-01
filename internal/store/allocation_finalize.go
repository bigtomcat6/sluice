package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
)

// AllocationFinalization is the frozen direct-member decision set and the
// actual path for an optional allocation-node rebind. Decisions carry the
// durable versions the terminal transaction must still see; Path names the
// resulting members, never a proposed revision.
type AllocationFinalization struct {
	Decisions []AllocationDecision
	Path      AllocationPath
}

type allocationFinalizePlan struct {
	decisions []AllocationDecision
	path      AllocationPath
}

// normalizeAllocationFinalization reuses the admission-time decision and path
// validators. Rule epochs and binding revisions are stamped from the CAS
// result, not trusted from the caller.
func normalizeAllocationFinalization(in *AllocationFinalization) (*allocationFinalizePlan, error) {
	if in == nil {
		return nil, nil
	}
	decisions, err := normalizeAllocationDecisions(AllocationTurnStart{Decisions: in.Decisions})
	if err != nil {
		return nil, err
	}
	byGroup := make(map[string]AllocationDecision, len(decisions))
	for _, decision := range decisions {
		byGroup[decision.GroupID] = decision
	}
	path, err := normalizeAllocationTurnPath(in.Path, byGroup)
	if err != nil {
		return nil, err
	}
	return &allocationFinalizePlan{decisions: decisions, path: path}, nil
}

func findAllocationDecision(decisions []AllocationDecision, groupID string) AllocationDecision {
	for _, decision := range decisions {
		if decision.GroupID == groupID {
			return decision
		}
	}
	return AllocationDecision{}
}

// allocationTerminalSuccess reports the relay success barrier: completed with
// no relay error and a completed final attempt with no error. A bare 200, a
// partial response, a cancellation or any failed attempt never qualifies.
func allocationTerminalSuccess(c Completion, f FailoverFinalization) bool {
	return c.Status == "completed" && c.ErrorCode == nil &&
		f.FinalAttempt != nil && f.FinalAttempt.Status == "completed" && f.FinalAttempt.ErrorCode == nil
}

// allocationFinalizationWins reports whether the frozen terminal evidence may
// move a direct-member binding: the relay completed with no relay error and the
// final attempt did the same. A bare 200, a partial response, a cancellation,
// a local capacity ending or any failed attempt never qualifies.
func allocationFinalizationWins(c Completion, f FailoverFinalization) bool {
	return f.Allocation != nil && f.EffectiveProvider != nil && f.EffectiveUpstream != nil &&
		allocationTerminalSuccess(c, f)
}

type allocationCurrentBinding struct {
	member   AllocationMember
	revision int64
	epoch    int64
}

type allocationBindingFence interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// BEGIN IMMEDIATE owns the same writer as Stage/Resolve. After this proof
// succeeds, a new publication cannot finish its durable stage before commit.
func allocationTargetAllowedTx(ctx context.Context, tx *sql.Tx, f FailoverFinalization) (bool, error) {
	publication, err := loadAllocationPublication(ctx, tx)
	if err != nil {
		return false, err
	}
	if publication.hasPending() || !publication.active.Valid || f.AllocationTargetGuard == nil {
		return false, nil
	}
	return f.AllocationTargetGuard(publication.active.String), nil
}

func invalidatedAllocationRecord(record, durable *AllocationRecord) (*AllocationRecord, error) {
	if record == nil {
		record = durable
	}
	if record == nil {
		return nil, nil
	}
	next := *record
	if durable != nil && next.Sequence <= durable.Sequence {
		if durable.Sequence == math.MaxInt64 {
			return nil, storeErr(CodeCompletionConflict, "allocation sequence exhausted")
		}
		next.Sequence = durable.Sequence + 1
	}
	next.State, next.Reason = "invalidated", "target_removed"
	return &next, nil
}

// loadAllocationBindings reads the rows a decision set refers to without
// applying a fence of its own. A missing row is reported as absent; the caller
// decides whether that is a valid ExpectedRevision=0 case or a lost CAS.
func loadAllocationBindings(ctx context.Context, q allocationBindingFence, hash, endpoint string, decisions []AllocationDecision) (map[string]allocationCurrentBinding, error) {
	out := make(map[string]allocationCurrentBinding, len(decisions))
	for _, decision := range decisions {
		var binding allocationCurrentBinding
		err := q.QueryRowContext(ctx, `SELECT member_kind,member_id,revision,rule_epoch FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id=?`,
			hash, endpoint, decision.GroupID).Scan(&binding.member.Kind, &binding.member.ID, &binding.revision, &binding.epoch)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, hotWriteError(err)
		}
		if (binding.member.Kind != "provider" && binding.member.Kind != "group") ||
			!configuredIDRE.MatchString(binding.member.ID) || binding.revision < 1 || binding.epoch < 1 {
			return nil, storeErr(CodeSchemaMalformed, "allocation binding row invalid")
		}
		// A row stamped with another rule epoch belongs to a superseded rule
		// set; it is not a current confirmed binding even if its revision
		// happens to match.
		if binding.epoch != decision.RuleEpoch {
			return nil, allocationConflict("allocation binding for %s is stale", decision.GroupID)
		}
		out[decision.GroupID] = binding
	}
	return out, nil
}

// stampAllocationFinalizePath produces the confirmed path for this transaction:
// a new binding takes revision 1, an actual member change bumps the expected
// revision, and an unchanged member keeps it. The result is the only source of
// a confirmed terminal path.
func stampAllocationFinalizePath(current map[string]allocationCurrentBinding, plan allocationFinalizePlan) (AllocationPath, error) {
	confirmed := AllocationPath{Source: plan.path.Source, Nodes: make([]AllocationStep, len(plan.path.Nodes))}
	for i, node := range plan.path.Nodes {
		decision := findAllocationDecision(plan.decisions, node.GroupID)
		revision := decision.ExpectedRevision
		binding, ok := current[node.GroupID]
		switch {
		case !ok:
			revision = 1
		case binding.member != decision.Member:
			revision = decision.ExpectedRevision + 1
		}
		node.RuleEpoch = decision.RuleEpoch
		node.BindingRevision = revision
		confirmed.Nodes[i] = node
	}
	return normalizeAllocationPath(confirmed)
}

// applyAllocationFinalization is the optional successful rebind inside the
// caller's finalization transaction. It returns false without writing when any
// head, publication, epoch or revision fence no longer matches; the caller
// still commits the real terminal and attempt evidence.
func applyAllocationFinalization(ctx context.Context, tx *sql.Tx, r TurnRequestRecord, requestID string, plan allocationFinalizePlan, f FailoverFinalization) (AllocationPath, bool, error) {
	session, exists, err := loadAllocationSession(ctx, tx, r.SessionHash, r.EndpointID)
	if err != nil {
		return AllocationPath{}, false, err
	}
	if !exists || session.head == nil || *session.head != requestID {
		return AllocationPath{}, false, nil
	}
	if err := checkAllocationRuleEpochs(ctx, tx, r.EndpointID, plan.decisions); err != nil {
		if errors.Is(err, ErrAllocationConflict) {
			return AllocationPath{}, false, nil
		}
		return AllocationPath{}, false, err
	}
	// The binding revision (and any row lost under ExpectedRevision=0) is the
	// last fence before the writes.
	if err := checkAllocationBindingRevisions(ctx, tx, r.SessionHash, r.EndpointID, plan.decisions); err != nil {
		if errors.Is(err, ErrAllocationConflict) {
			return AllocationPath{}, false, nil
		}
		return AllocationPath{}, false, err
	}
	current, err := loadAllocationBindings(ctx, tx, r.SessionHash, r.EndpointID, plan.decisions)
	if err != nil {
		if errors.Is(err, ErrAllocationConflict) {
			return AllocationPath{}, false, nil
		}
		return AllocationPath{}, false, err
	}
	confirmed, err := stampAllocationFinalizePath(current, plan)
	if err != nil {
		return AllocationPath{}, false, err
	}

	// The session row is the existing provider/model continuation. Its head is
	// the only owner allowed to move it, so the CAS keeps a late completion
	// from overwriting a newer turn. Activity keeps the started-at MAX rule.
	res, err := tx.ExecContext(ctx, `UPDATE session_bindings SET provider_id=?,model_id=?,last_activity_at_ms=MAX(last_activity_at_ms,?) WHERE session_hash=? AND endpoint_id=? AND head_request_id=?`,
		*f.EffectiveProvider, r.ModelID, r.StartedAtMS, r.SessionHash, r.EndpointID, requestID)
	if err != nil {
		return AllocationPath{}, false, allocationWriteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return AllocationPath{}, false, hotWriteError(err)
	}
	if n != 1 {
		return AllocationPath{}, false, nil
	}

	for _, node := range confirmed.Nodes {
		decision := findAllocationDecision(plan.decisions, node.GroupID)
		binding, ok := current[node.GroupID]
		if ok && binding.member == decision.Member {
			continue
		}
		if err := writeAllocationBindingTx(ctx, tx, r.SessionHash, r.EndpointID, decision); err != nil {
			return AllocationPath{}, false, err
		}
	}
	// The continuation is keyed by the actual provider and public model. It
	// stays separate from the direct-member binding above.
	turn := TurnStartInput{RequestID: requestID, Binding: TurnBinding{
		SessionHash: r.SessionHash, EndpointID: r.EndpointID,
		ProviderID: *f.EffectiveProvider, ModelID: r.ModelID,
	}}
	if err := writeAllocationContinuationTx(ctx, tx, turn, confirmed); err != nil {
		return AllocationPath{}, false, err
	}
	// The CAS succeeded: the terminal transaction owns this head, even if a
	// same-member move left every node revision untouched.
	return confirmed, true, nil
}

// allocationFinalizationApplied is the read-only retry check for an already
// terminal request. It succeeds only when the durable binding state and
// continuation are exactly the post-state this digest would have produced, so
// a skipped CAS can never be reported as an applied member change.
func allocationFinalizationApplied(ctx context.Context, q allocationBindingFence, r TurnRequestRecord, requestID string, plan allocationFinalizePlan, f FailoverFinalization) (bool, error) {
	session, exists, err := loadAllocationSession(ctx, q, r.SessionHash, r.EndpointID)
	if err != nil {
		return false, err
	}
	if !exists || session.head == nil || *session.head != requestID ||
		session.provider != *f.EffectiveProvider || session.model != r.ModelID {
		return false, nil
	}
	publication, err := loadAllocationPublication(ctx, q)
	if err != nil {
		return false, err
	}
	if publication.hasPending() || !publication.active.Valid {
		return false, nil
	}
	if err := checkAllocationRuleEpochs(ctx, q, r.EndpointID, plan.decisions); err != nil {
		if errors.Is(err, ErrAllocationConflict) {
			return false, nil
		}
		return false, err
	}
	post := make(map[string]allocationCurrentBinding, len(plan.decisions))
	for _, decision := range plan.decisions {
		var binding allocationCurrentBinding
		err := q.QueryRowContext(ctx, `SELECT member_kind,member_id,revision,rule_epoch FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id=?`,
			r.SessionHash, r.EndpointID, decision.GroupID).Scan(&binding.member.Kind, &binding.member.ID, &binding.revision, &binding.epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, hotWriteError(err)
		}
		if binding.epoch < 1 || binding.revision < 1 {
			return false, storeErr(CodeSchemaMalformed, "allocation binding row invalid")
		}
		// The winning transaction stamps the decision's epoch and, when the
		// member actually changes, bumps the expected revision by exactly one.
		// Either revision can be this digest's post-state because a retry can
		// no longer tell whether the member change happened in this winner or
		// an equal one. The continuation head/path check below is the real
		// proof that this request committed the rebind.
		if binding.epoch != decision.RuleEpoch || binding.member != decision.Member {
			return false, nil
		}
		switch decision.ExpectedRevision {
		case 0:
			if binding.revision != 1 {
				return false, nil
			}
		default:
			if binding.revision != decision.ExpectedRevision && binding.revision != decision.ExpectedRevision+1 {
				return false, nil
			}
		}
		post[decision.GroupID] = binding
	}
	// This digest's post-state revision is whatever the winner actually wrote:
	// unchanged members keep the expected revision, a real member change bumps
	// it by one, and a new row is revision 1. Build the path from that durable
	// result instead of re-deriving a proposal.
	postConfirmed := AllocationPath{Source: plan.path.Source, Nodes: make([]AllocationStep, len(plan.path.Nodes))}
	for i, node := range plan.path.Nodes {
		binding := post[node.GroupID]
		decision := findAllocationDecision(plan.decisions, node.GroupID)
		postConfirmed.Nodes[i] = AllocationStep{
			NodeKey:         node.NodeKey,
			GroupID:         node.GroupID,
			Member:          decision.Member,
			RuleEpoch:       decision.RuleEpoch,
			BindingRevision: binding.revision,
		}
	}
	postConfirmed, err = normalizeAllocationPath(postConfirmed)
	if err != nil {
		return false, err
	}
	// The continuation must already hold the confirmed provider/model/path for
	// this request; otherwise the terminal transaction skipped the rebind.
	var provider, model, head, raw string
	err = q.QueryRowContext(ctx, `SELECT provider_id,model_id,head_request_id,path_json FROM allocation_continuations WHERE session_hash=? AND endpoint_id=?`,
		r.SessionHash, r.EndpointID).Scan(&provider, &model, &head, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, hotWriteError(err)
	}
	if !configuredIDRE.MatchString(provider) || !configuredIDRE.MatchString(model) || !validHex(head, 32) ||
		provider != *f.EffectiveProvider || model != r.ModelID || head != requestID {
		return false, nil
	}
	stored, err := decodeAllocationContinuation(raw)
	if err != nil {
		return false, err
	}
	return allocationPathEqual(&stored, &postConfirmed), nil
}

// allocationWinningEvidence is the decisive per-attempt evidence of the attempt
// this terminal ended. A request that never entered allocation scope has no
// entry, because the durable record carries the request-level scope and one
// closed entry per persisted attempt.
type allocationWinningEvidence struct{ legacy bool }

// loadAllocationWinningEvidence reads the durable per-attempt scope/path of the
// final attempt inside the caller's terminal transaction. The effective provider
// and a nil allocation payload are never evidence: a request admitted inside an
// allocation node may legally finish on an outer legacy provider, while a
// member-internal allocation success keeps its real path. The winning attempt may
// sit above the bounded base prefix, so the evidence is assembled from the full
// base+overflow record.
func loadAllocationWinningEvidence(ctx context.Context, q interface {
	allocationRowQueryer
	allocationRowsQueryer
}, requestID string, number int64) (allocationWinningEvidence, error) {
	var out allocationWinningEvidence
	if number < 1 {
		return out, nil
	}
	record, err := loadAllocationRecordFull(ctx, q, requestID)
	if err != nil || record == nil || record.Scope != "allocation" {
		return out, err
	}
	for _, attempt := range record.Attempts {
		if attempt.Number == number {
			// The normalizer already enforces the closed pairs; checking both
			// fields here names the contract this terminal relies on.
			out.legacy = attempt.Scope == "legacy" && attempt.Path == nil
		}
	}
	return out, nil
}

// clearLegacyContinuationTx removes only the inapplicable provider/model
// continuation after an outer legacy send won this head. The long-term node
// bindings stay untouched, and the head_request_id fence keeps a newer
// continuation safe even if a stale caller slips past the CAS.
func clearLegacyContinuationTx(ctx context.Context, tx *sql.Tx, r TurnRequestRecord, requestID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM allocation_continuations WHERE session_hash=? AND endpoint_id=? AND head_request_id=?`, r.SessionHash, r.EndpointID, requestID)
	return hotWriteError(err)
}

// prepareTerminalAllocationRecord pins the terminal observation to the path the
// transaction actually confirmed. Without a winning rebind the previously
// confirmed path is retained instead of publishing a proposal; an outer legacy
// success has no allocation path to publish, so it clears the stale one.
func prepareTerminalAllocationRecord(ctx context.Context, tx *sql.Tx, requestID string, record *AllocationRecord, confirmed *AllocationPath, legacyWin bool) (*AllocationRecord, error) {
	if record == nil {
		return nil, nil
	}
	next := *record
	old, err := loadAllocationRecordRow(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	switch {
	case confirmed != nil:
		path := *confirmed
		next.Path = &path
	case legacyWin:
		next.Path = nil
	case old != nil && old.Path != nil:
		path := *old.Path
		next.Path = &path
	default:
		// No confirmed node binding exists, so a proposed path must not become
		// the terminal observation either.
		next.Path = nil
	}
	normalized, err := normalizeAllocationRecord(next)
	if err != nil {
		return nil, err
	}
	return &normalized, nil
}

// allocationOwnerAllowed keeps an allocation request from publishing a member
// change its terminal transaction skipped. Legacy payloads keep their existing
// owner semantics unchanged.
func allocationOwnerAllowed(f FailoverFinalization, applied bool) bool {
	return f.Allocation == nil || applied
}
