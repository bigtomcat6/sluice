package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"sluice/internal/routepolicy"
)

// AllocationEntryStart is one late-admission selection for an existing
// in-flight request. It carries the complete actual or proposed path and the
// versions the transaction must still see. ExpectedHead and Observation are
// required: an entry never creates a request and never invents a session head.
type AllocationEntryStart struct {
	RequestID, SessionHash, EndpointID, ModelID string
	ExpectedHead                                *string
	Decisions                                   []AllocationDecision
	Path                                        AllocationPath
	Observation                                 *AllocationRecord
}

// AllocationEntryCommit is the post-transaction result. ActualPath is the full
// proposal with the revision baseline each node now has; it is next-attempt
// evidence, never proof that an outer proposal became the confirmed binding.
// Observation is the durable record the transaction wrote or kept. A later
// entry repeats only the attempt/wait facts the caller asserted; omitted facts
// stay durable without being re-read, while a first entry returns the
// reconstructed record.
type AllocationEntryCommit struct {
	ActualPath  AllocationPath
	Observation AllocationRecord
}

type allocationEntryBindingClass uint8

const (
	allocationEntryBindingMissing allocationEntryBindingClass = iota
	allocationEntryBindingUnchanged
	allocationEntryBindingProposal
	allocationEntryBindingApplied
	allocationEntryBindingStale
)

type allocationEntryBinding struct {
	class    allocationEntryBindingClass
	member   AllocationMember
	revision int64
	epoch    int64
}

// checkAllocationEntrySource proves that Source and every allocation node name
// the same execution-tree occurrence. NodeKey is the frozen source-position key
// of its group occurrence (route/group/member/rule/else), never an independent
// label; a provider member is a leaf and cannot contain an inner step. Wrapper
// rules/failover groups stay legal because the key is built from the actual
// Source prefix rather than a flattened constant.
func checkAllocationEntrySource(path AllocationPath) error {
	invalid := func() error {
		return storeErr(CodeInvalidInput, "allocation path source invalid")
	}
	if len(path.Source) < 1 || path.Source[0].Kind != routepolicy.StepRoute {
		return invalid()
	}
	for _, node := range path.Nodes {
		found := false
		for i, step := range path.Source {
			if step.Kind != routepolicy.StepGroup || step.ID != node.GroupID ||
				allocationEntrySourceKey(path.Source[:i+1]) != node.NodeKey {
				continue
			}
			if found {
				return invalid()
			}
			found = true
			if i+1 >= len(path.Source) || path.Source[i+1].Kind != routepolicy.StepMember {
				return invalid()
			}
			switch node.Member.Kind {
			case "provider":
				if i+2 != len(path.Source) {
					return invalid()
				}
			case "group":
				if i+2 >= len(path.Source) || path.Source[i+2].Kind != routepolicy.StepGroup ||
					path.Source[i+2].ID != node.Member.ID {
					return invalid()
				}
			default:
				return invalid()
			}
		}
		if !found {
			return invalid()
		}
	}
	return nil
}

// allocationEntrySourceKey mirrors routepolicy's frozen ExecutionNode.Key
// format. The store validates the caller's NodeKey without rebuilding the graph.
func allocationEntrySourceKey(source []routepolicy.Step) string {
	var b strings.Builder
	for i, step := range source {
		if i > 0 {
			b.WriteByte('/')
		}
		switch step.Kind {
		case routepolicy.StepRoute:
			b.WriteString("route[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case routepolicy.StepGroup:
			b.WriteString("group:")
			b.WriteString(step.ID)
		case routepolicy.StepMember:
			b.WriteString("member[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case routepolicy.StepRule:
			b.WriteString("rule[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case routepolicy.StepElse:
			b.WriteString("else")
		}
	}
	return b.String()
}

// loadAllocationEntryBindings classifies every decision's current row without
// applying any fence of its own. Unlike a terminal CAS, a row stamped with a
// superseded rule epoch is a legal initial-selection target: only missing rows
// and rows whose epoch no longer matches the current rule set may be written.
// A current valid row is never changed, even when the proposal names another
// member, because that is the legal outer HTTP-fallback proposal.
func loadAllocationEntryBindings(ctx context.Context, q allocationRowQueryer, hash, endpoint string, decisions []AllocationDecision) (map[string]allocationEntryBinding, error) {
	out := make(map[string]allocationEntryBinding, len(decisions))
	for _, decision := range decisions {
		var binding allocationEntryBinding
		err := q.QueryRowContext(ctx, `SELECT member_kind,member_id,rule_epoch,revision FROM allocation_bindings WHERE session_hash=? AND endpoint_id=? AND group_id=?`,
			hash, endpoint, decision.GroupID).Scan(&binding.member.Kind, &binding.member.ID, &binding.epoch, &binding.revision)
		if errors.Is(err, sql.ErrNoRows) {
			if decision.ExpectedRevision != 0 {
				return nil, allocationConflict("allocation binding for %s disappeared", decision.GroupID)
			}
			binding.class = allocationEntryBindingMissing
			out[decision.GroupID] = binding
			continue
		}
		if err != nil {
			return nil, hotWriteError(err)
		}
		if (binding.member.Kind != "provider" && binding.member.Kind != "group") ||
			!configuredIDRE.MatchString(binding.member.ID) || binding.epoch < 1 || binding.revision < 1 {
			return nil, storeErr(CodeSchemaMalformed, "allocation binding row invalid")
		}
		switch {
		case binding.epoch != decision.RuleEpoch:
			if binding.epoch > decision.RuleEpoch {
				// A newer row cannot be an invalidated initial selection; the
				// frozen decision would go backwards.
				return nil, allocationConflict("allocation binding for %s is from a newer rule epoch", decision.GroupID)
			}
			// A zero expected revision only means the key must not exist yet.
			if decision.ExpectedRevision == 0 || binding.revision != decision.ExpectedRevision {
				return nil, allocationConflict("allocation binding for %s changed", decision.GroupID)
			}
			binding.class = allocationEntryBindingStale
		case binding.revision == decision.ExpectedRevision:
			if binding.member == decision.Member {
				binding.class = allocationEntryBindingUnchanged
			} else {
				binding.class = allocationEntryBindingProposal
			}
		case binding.revision == decision.ExpectedRevision+1:
			// This is either the post-state this same request already wrote or
			// another writer moved the row. The caller accepts it only behind
			// durable observation evidence.
			if binding.member != decision.Member {
				return nil, allocationConflict("allocation binding for %s changed", decision.GroupID)
			}
			binding.class = allocationEntryBindingApplied
		default:
			return nil, allocationConflict("allocation binding for %s changed", decision.GroupID)
		}
		out[decision.GroupID] = binding
	}
	return out, nil
}

// stampAllocationEntryPath builds the full actual path and its post-transaction
// revision baseline. A missing row becomes revision 1, a stale-epoch row is
// rewritten as a fresh initial selection at the next revision, and current
// rows keep their revision. allConfirmed is false as soon as one current valid
// binding still names a different member.
func stampAllocationEntryPath(bindings map[string]allocationEntryBinding, decisions map[string]AllocationDecision, path AllocationPath) (AllocationPath, int, int, bool, error) {
	actual := AllocationPath{Source: path.Source, Nodes: make([]AllocationStep, len(path.Nodes))}
	writes, applied := 0, 0
	allConfirmed := true
	for i, node := range path.Nodes {
		decision := decisions[node.GroupID]
		binding := bindings[node.GroupID]
		revision := int64(0)
		switch binding.class {
		case allocationEntryBindingMissing:
			revision = 1
			writes++
		case allocationEntryBindingStale:
			revision = decision.ExpectedRevision + 1
			writes++
		case allocationEntryBindingUnchanged:
			revision = binding.revision
		case allocationEntryBindingProposal:
			revision = binding.revision
			allConfirmed = false
		case allocationEntryBindingApplied:
			revision = binding.revision
			applied++
		default:
			return AllocationPath{}, 0, 0, false, storeErr(CodeInvalidInput, "allocation entry binding state invalid")
		}
		actual.Nodes[i] = AllocationStep{
			NodeKey:         node.NodeKey,
			GroupID:         node.GroupID,
			Member:          decision.Member,
			RuleEpoch:       decision.RuleEpoch,
			BindingRevision: revision,
		}
	}
	normalized, err := normalizeAllocationPath(actual)
	if err != nil {
		return AllocationPath{}, 0, 0, false, err
	}
	return normalized, writes, applied, allConfirmed, nil
}

// checkAllocationEntryAttempts keeps the observation on the real durable
// attempt prefix. The entry transaction never writes an attempt row; the store
// reconstructs every omitted fact from its own base/overflow evidence and the
// real send rows. A supplied allocation-scoped attempt must already be durable,
// and a legacy assertion is only a restatement of a real send row. The caller
// loads the real row of every attempt fact it merges, so the full leaf-provider
// proof stays exact without scanning attempts it never touches.
func checkAllocationEntryAttempts(rows map[int64]allocationAttemptRow, facts *allocationFacts, modelID string) error {
	for number, row := range rows {
		if row.model != modelID {
			return allocationConflict("allocation entry attempt row invalid")
		}
		if number > MaxAttempts {
			return allocationConflict("allocation entry attempt evidence is incomplete")
		}
	}
	return facts.validateLeafProviders(rows, true)
}

func checkAllocationAttemptSnapshots(record *AllocationRecord, facts *allocationFacts, rows map[int64]allocationAttemptRow) error {
	for number, row := range rows {
		attempt, ok := facts.attempts[number]
		if !ok && record.Scope == "allocation" {
			return allocationConflict("the allocation attempt evidence is incomplete")
		}
		if leaf := allocationAttemptLeafProvider(attempt.Path); leaf != "" && leaf != row.provider {
			return allocationConflict("allocation attempt provider changed")
		}
	}
	return nil
}

// CheckAllocationEntryPrefix checks the durable count and tail of a prefix
// this request already owns, without reconstructing prior attempts or waits.
func (s *Store) CheckAllocationEntryPrefix(ctx context.Context, requestID string, count int64, last AllocationAttempt, persisted bool) error {
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()
	request, err := loadTurnRequest(ctx, tx, requestID)
	if err != nil {
		return err
	}
	if request.AttemptCount != count || request.Status != "inflight" {
		return allocationConflict("the durable attempt prefix changed")
	}
	base, err := loadAllocationRecordRow(ctx, tx, requestID)
	if err != nil {
		return err
	}
	if base == nil && persisted {
		return allocationConflict("the allocation observation disappeared")
	}
	if count == 0 {
		return nil
	}
	row, err := loadAllocationAttemptRow(ctx, tx, requestID, count)
	if err != nil {
		return err
	}
	if row.model != request.ModelID {
		return allocationConflict("allocation entry attempt row invalid")
	}
	if base == nil {
		return nil // The owned prefix is still legacy; the first writer reconstructs it.
	}
	overflow, err := loadAllocationOverflowRows(ctx, tx, requestID, []int64{count})
	if err != nil {
		return err
	}
	facts, err := newAllocationFacts(base, overflow)
	if err != nil {
		return err
	}
	if err := checkAllocationAttemptSnapshots(base, facts, map[int64]allocationAttemptRow{count: row}); err != nil {
		return err
	}
	if durable, ok := facts.attempts[count]; ok && (durable.Scope != last.Scope || !allocationPathEqual(durable.Path, last.Path)) {
		return allocationConflict("allocation attempt evidence changed")
	}
	return nil
}

func allocationAttemptLeafProvider(path *AllocationPath) string {
	if path == nil || len(path.Nodes) == 0 {
		return ""
	}
	last := path.Nodes[len(path.Nodes)-1]
	if last.Member.Kind == "provider" {
		return last.Member.ID
	}
	return ""
}

// EnterAllocationPath durably admits the complete actual/proposed path for an
// existing in-flight request. It is deliberately narrower than a new turn: no
// request row, start/activity time, provider/model binding, attempt count or
// continuation is written. Every node fence, the session head and the
// publication journal are checked in the same transaction as the observation.
func (s *Store) EnterAllocationPath(ctx context.Context, in AllocationEntryStart) (AllocationEntryCommit, error) {
	if !validHex(in.RequestID, 32) || !validHex(in.SessionHash, 64) ||
		!configuredIDRE.MatchString(in.EndpointID) || !configuredIDRE.MatchString(in.ModelID) ||
		in.ExpectedHead == nil || !validHex(*in.ExpectedHead, 32) {
		return AllocationEntryCommit{}, storeErr(CodeInvalidInput, "allocation entry identity invalid")
	}
	if in.Observation == nil {
		return AllocationEntryCommit{}, storeErr(CodeInvalidInput, "allocation entry observation is required")
	}
	decisions, err := normalizeAllocationDecisions(AllocationTurnStart{Decisions: in.Decisions})
	if err != nil {
		return AllocationEntryCommit{}, err
	}
	decisionsByGroup := make(map[string]AllocationDecision, len(decisions))
	for _, decision := range decisions {
		decisionsByGroup[decision.GroupID] = decision
	}
	path, err := normalizeAllocationTurnPath(in.Path, decisionsByGroup)
	if err != nil {
		return AllocationEntryCommit{}, err
	}
	if err := checkAllocationEntrySource(path); err != nil {
		return AllocationEntryCommit{}, err
	}
	candidate := *in.Observation
	if candidate.Scope != "allocation" {
		return AllocationEntryCommit{}, storeErr(CodeInvalidInput, "allocation entry observation scope invalid")
	}
	// Only the transaction's CAS result may establish a confirmed path.
	candidate.Path = nil
	observation, err := normalizeAllocationRecord(candidate)
	if err != nil {
		return AllocationEntryCommit{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AllocationEntryCommit{}, allocationWriteError(err)
	}
	defer tx.Rollback()

	request, err := loadTurnRequest(ctx, tx, in.RequestID)
	if err != nil {
		if storeCode(err, CodeRequestNotFound) {
			return AllocationEntryCommit{}, allocationConflict("allocation entry request is missing")
		}
		return AllocationEntryCommit{}, err
	}
	if request.SessionHash != in.SessionHash || request.EndpointID != in.EndpointID ||
		request.ModelID != in.ModelID || request.Status != "inflight" {
		return AllocationEntryCommit{}, allocationConflict("allocation entry request identity changed")
	}
	session, exists, err := loadAllocationSession(ctx, tx, in.SessionHash, in.EndpointID)
	if err != nil {
		return AllocationEntryCommit{}, err
	}
	if !exists || session.head == nil || *session.head != *in.ExpectedHead || *in.ExpectedHead != in.RequestID {
		return AllocationEntryCommit{}, allocationConflict("allocation entry session head changed")
	}
	publication, err := loadAllocationPublication(ctx, tx)
	if err != nil {
		return AllocationEntryCommit{}, err
	}
	if publication.hasPending() {
		return AllocationEntryCommit{}, allocationConflict("allocation publication is pending")
	}
	if !publication.active.Valid {
		return AllocationEntryCommit{}, allocationConflict("allocation rules are not published")
	}
	if err := checkAllocationRuleEpochs(ctx, tx, in.EndpointID, decisions); err != nil {
		return AllocationEntryCommit{}, err
	}

	old, err := loadAllocationRecordRow(ctx, tx, in.RequestID)
	if err != nil {
		return AllocationEntryCommit{}, err
	}
	if old != nil && old.Sequence > observation.Sequence {
		return AllocationEntryCommit{}, allocationConflict("allocation entry observation sequence moved backwards")
	}
	var (
		attemptRows map[int64]allocationAttemptRow
		overflow    map[int64]allocationOverflowRow
	)
	if old == nil {
		// The first entry is the only writer that reconstructs the legacy send
		// prefix; there are no durable allocation facts to merge yet.
		attemptRows, err = loadAllocationAttemptRows(ctx, tx, in.RequestID, request.AttemptCount)
		if err != nil {
			return AllocationEntryCommit{}, err
		}
		overflow, err = loadAllocationOverflowAll(ctx, tx, in.RequestID)
		if err != nil {
			return AllocationEntryCommit{}, err
		}
	} else {
		// A later entry merges only the facts the caller asserts. Reading every
		// overflow row and real send row here would scan a growing history under
		// the single SQLite writer; the bounded base prefix is cheap to read.
		numbers := allocationOverflowNumbers(observation)
		if request.AttemptCount > allocationBaseAttempts {
			numbers = append(numbers, request.AttemptCount)
		}
		overflow, err = loadAllocationOverflowRows(ctx, tx, in.RequestID, numbers)
		if err != nil {
			return AllocationEntryCommit{}, err
		}
		baseLimit := request.AttemptCount
		if baseLimit > allocationBaseAttempts {
			baseLimit = allocationBaseAttempts
		}
		attemptRows, err = loadAllocationAttemptRows(ctx, tx, in.RequestID, baseLimit)
		if err != nil {
			return AllocationEntryCommit{}, err
		}
		if int64(len(attemptRows)) != baseLimit {
			return AllocationEntryCommit{}, allocationConflict("the durable attempt prefix changed")
		}
		touched, err := loadAllocationAttemptRowsFor(ctx, tx, in.RequestID, allocationEntryAttemptNumbers(observation, overflow, request.AttemptCount))
		if err != nil {
			return AllocationEntryCommit{}, err
		}
		for number, row := range touched {
			attemptRows[number] = row
		}
	}
	facts, err := newAllocationFacts(old, overflow)
	if err != nil {
		return AllocationEntryCommit{}, err
	}
	if old == nil {
		if err := facts.fillLegacy(attemptRows, request.AttemptCount); err != nil {
			return AllocationEntryCommit{}, err
		}
	} else if err := checkAllocationAttemptSnapshots(old, facts, attemptRows); err != nil {
		return AllocationEntryCommit{}, err
	}
	// The caller sends only metadata and pending waits. Omitted attempt facts
	// stay durable; an allocation-scoped attempt is accepted only when the
	// store already recorded it.
	if err := facts.overlay(observation, request.AttemptCount, 0, attemptRows, false); err != nil {
		return AllocationEntryCommit{}, err
	}
	if err := checkAllocationEntryAttempts(attemptRows, facts, request.ModelID); err != nil {
		return AllocationEntryCommit{}, err
	}
	bindings, err := loadAllocationEntryBindings(ctx, tx, in.SessionHash, in.EndpointID, decisions)
	if err != nil {
		return AllocationEntryCommit{}, err
	}
	actual, writes, applied, allConfirmed, err := stampAllocationEntryPath(bindings, decisionsByGroup, path)
	if err != nil {
		return AllocationEntryCommit{}, err
	}

	// Applied rows are only acceptable behind a durable post-state. A mixed
	// applied/pending state, or a same-sequence record that still needs a
	// binding write, cannot be called idempotent. The revision+1 exception is
	// only a same-sequence replay whose complete confirmed post-state (and the
	// full canonical observation) already matches; a new sequence can never
	// reinterpret a pre-existing row as this call's own write.
	sameSequence := old != nil && old.Sequence == observation.Sequence
	if writes > 0 && (applied > 0 || sameSequence) {
		return AllocationEntryCommit{}, allocationConflict("allocation entry post-state is partial")
	}
	if applied > 0 && (!sameSequence || !allConfirmed ||
		old.Path == nil || !allocationPathEqual(old.Path, &actual)) {
		return AllocationEntryCommit{}, allocationConflict("allocation entry post-state is unproven")
	}
	if sameSequence && (!allConfirmed || writes != 0 ||
		old.Path == nil || !allocationPathEqual(old.Path, &actual)) {
		return AllocationEntryCommit{}, allocationConflict("allocation entry replay is unproven")
	}

	if allConfirmed {
		confirmed, err := normalizeAllocationPath(actual)
		if err != nil {
			return AllocationEntryCommit{}, err
		}
		observation.Path = &confirmed
	} else if old != nil && old.Path != nil {
		previous := *old.Path
		observation.Path = &previous
	} else {
		observation.Path = nil
	}

	if old != nil && old.Sequence == observation.Sequence {
		if !allocationSuppliedFactsMatch(old, overflow, observation) {
			return AllocationEntryCommit{}, allocationConflict("allocation entry observation conflicts")
		}
	}

	// Write only missing or superseded rule-epoch nodes. A current valid
	// binding is never rewritten, even when the proposed member differs.
	for _, node := range path.Nodes {
		binding := bindings[node.GroupID]
		if binding.class != allocationEntryBindingMissing && binding.class != allocationEntryBindingStale {
			continue
		}
		if err := writeAllocationBindingTx(ctx, tx, in.SessionHash, in.EndpointID, decisionsByGroup[node.GroupID]); err != nil {
			return AllocationEntryCommit{}, err
		}
	}
	if old == nil || old.Sequence < observation.Sequence {
		base, changed, err := facts.record(observation)
		if err != nil {
			return AllocationEntryCommit{}, err
		}
		if err := writeAllocationFactsTx(ctx, tx, in.RequestID, base, changed); err != nil {
			return AllocationEntryCommit{}, err
		}
	}
	full := facts.fullRecord(observation)
	if old != nil {
		// A later entry kept every omitted fact without re-reading it. The
		// caller's own facts already carry that evidence, so repeat only the
		// asserted facts rather than a partial reconstruction of the history.
		full.Attempts = observation.Attempts
		full.Waits = observation.Waits
	}
	normalized, err := normalizeAllocationRecord(full)
	if err != nil {
		return AllocationEntryCommit{}, err
	}
	if err := tx.Commit(); err != nil {
		return AllocationEntryCommit{}, allocationWriteError(err)
	}
	return AllocationEntryCommit{ActualPath: actual, Observation: normalized}, nil
}
