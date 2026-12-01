package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"sluice/internal/jsonstrict"
	"sluice/internal/routepolicy"
)

// Bound allocation observations to the same 64 KiB detail payload as every
// other durable JSON projection while independently bounding their structure.
const (
	allocationRecordVersion     = 1
	maxAllocationRecordBytes    = 64 << 10
	maxAllocationNodeKeyBytes   = 512
	maxAllocationPathInputNodes = routepolicy.MaxDepth * 4
)

// AllocationMember is one selected direct member of an allocation node. The
// kind/id pair is the durable member identity; a provider key is never treated
// as the node binding identity.
type AllocationMember struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// AllocationStep is one confirmed allocation-node binding on an actual path.
// NodeKey is the frozen source-position key, while GroupID is the stable group
// identity. RuleEpoch and BindingRevision are the versions that won the
// transaction.
type AllocationStep struct {
	NodeKey         string           `json:"node_key"`
	GroupID         string           `json:"group_id"`
	Member          AllocationMember `json:"member"`
	RuleEpoch       int64            `json:"rule_epoch"`
	BindingRevision int64            `json:"binding_revision"`
}

// AllocationPath is the actual source route plus every confirmed allocation
// node on it. Source preserves the actual route source; Nodes keeps one entry
// per group binding.
type AllocationPath struct {
	Source []routepolicy.Step `json:"source"`
	Nodes  []AllocationStep   `json:"nodes"`
}

// AllocationWait is one accumulated wait bucket for a real attempt. Kind is
// capacity or upstream_429; raw response headers are never retained.
type AllocationWait struct {
	Attempt   int64  `json:"attempt"`
	Kind      string `json:"kind"`
	ElapsedMS int64  `json:"elapsed_ms"`
}

// AllocationAttempt is one durably persisted attempt and its actual execution
// scope/path. Scope is independent of the request-level scope.
type AllocationAttempt struct {
	Number int64           `json:"number"`
	Scope  string          `json:"scope"`
	Path   *AllocationPath `json:"path"`
}

// AllocationRecord is the bounded, content-free request observation stored in
// request_allocations. Path is only the confirmed node path; pending or
// optimistic selections stay out of it.
type AllocationRecord struct {
	Version  int                 `json:"version"`
	Sequence int64               `json:"sequence"`
	Scope    string              `json:"scope"`
	State    string              `json:"state"`
	Reason   string              `json:"reason"`
	Path     *AllocationPath     `json:"path"`
	Attempts []AllocationAttempt `json:"attempts"`
	Waits    []AllocationWait    `json:"waits"`
}

var allocationRecordStates = map[string]bool{
	"unassigned": true, "bound": true, "waiting_capacity": true,
	"waiting_429": true, "finalize_pending": true, "invalidated": true,
}

var allocationRecordReasons = map[string]bool{
	"initial": true, "http_failover": true, "target_removed": true,
	"model_incompatible": true, "member_removed": true, "rules_changed": true,
	"record_reclaimed": true,
}

func validAllocationStep(step routepolicy.Step) bool {
	return (step.Kind == routepolicy.StepRoute || step.Kind == routepolicy.StepGroup || step.Kind == routepolicy.StepMember || step.Kind == routepolicy.StepRule || step.Kind == routepolicy.StepElse) &&
		step.Index >= 0 && step.Index <= 31 && (step.ID == "" || configuredIDRE.MatchString(step.ID))
}

func normalizeAllocationPath(path AllocationPath) (AllocationPath, error) {
	if len(path.Source) < 1 || len(path.Source) > 1+2*routepolicy.MaxDepth {
		return AllocationPath{}, storeErr(CodeInvalidInput, "allocation source path invalid")
	}
	out := AllocationPath{Source: make([]routepolicy.Step, len(path.Source))}
	for i, step := range path.Source {
		if !validAllocationStep(step) {
			return AllocationPath{}, storeErr(CodeInvalidInput, "allocation source path invalid")
		}
		out.Source[i] = step
	}
	if len(path.Nodes) > maxAllocationPathInputNodes {
		return AllocationPath{}, storeErr(CodeInvalidInput, "allocation node path invalid")
	}
	seen := make(map[string]bool, len(path.Nodes))
	for _, node := range path.Nodes {
		if len(node.NodeKey) < 1 || len(node.NodeKey) > maxAllocationNodeKeyBytes || !validAllocationNodeKey(node.NodeKey) ||
			!configuredIDRE.MatchString(node.GroupID) || (node.Member.Kind != "provider" && node.Member.Kind != "group") ||
			!configuredIDRE.MatchString(node.Member.ID) || node.RuleEpoch < 1 || node.BindingRevision < 1 {
			return AllocationPath{}, storeErr(CodeInvalidInput, "allocation node path invalid")
		}
		if seen[node.GroupID] {
			continue
		}
		seen[node.GroupID] = true
		out.Nodes = append(out.Nodes, node)
	}
	if len(out.Nodes) < 1 || len(out.Nodes) > routepolicy.MaxDepth {
		return AllocationPath{}, storeErr(CodeInvalidInput, "allocation node path invalid")
	}
	return out, nil
}

func validAllocationNodeKey(key string) bool {
	for i := range key {
		if key[i] < 0x20 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

func normalizeAllocationRecord(r AllocationRecord) (AllocationRecord, error) {
	invalid := func() (AllocationRecord, error) {
		return AllocationRecord{}, storeErr(CodeInvalidInput, "allocation record invalid")
	}
	if r.Version != allocationRecordVersion || r.Sequence < 1 || (r.Scope != "legacy" && r.Scope != "allocation") ||
		!allocationRecordStates[r.State] || !allocationRecordReasons[r.Reason] {
		return invalid()
	}
	out := AllocationRecord{Version: r.Version, Sequence: r.Sequence, Scope: r.Scope, State: r.State, Reason: r.Reason}
	if r.Path != nil {
		path, err := normalizeAllocationPath(*r.Path)
		if err != nil {
			return invalid()
		}
		out.Path = &path
	} else if r.Scope == "allocation" {
		out.Path = nil
	} else if r.Scope == "legacy" {
		out.Path = nil
	}
	if r.Scope == "legacy" && r.Path != nil {
		return invalid()
	}
	if len(r.Attempts) > MaxAttempts {
		return invalid()
	}
	numbers := make(map[int64]bool, len(r.Attempts))
	for _, attempt := range r.Attempts {
		if attempt.Number < 1 || attempt.Number > MaxAttempts || numbers[attempt.Number] || (attempt.Scope != "legacy" && attempt.Scope != "allocation") {
			return invalid()
		}
		numbers[attempt.Number] = true
		next := attempt
		if attempt.Path != nil {
			path, err := normalizeAllocationPath(*attempt.Path)
			if err != nil {
				return invalid()
			}
			next.Path = &path
		}
		if attempt.Scope == "legacy" {
			if attempt.Path != nil {
				return invalid()
			}
			next.Path = nil
		} else if attempt.Path == nil {
			return invalid()
		}
		out.Attempts = append(out.Attempts, next)
	}
	sort.Slice(out.Attempts, func(i, j int) bool { return out.Attempts[i].Number < out.Attempts[j].Number })

	if len(r.Waits) > 2*MaxAttempts {
		return invalid()
	}
	waits := make(map[string]int64, len(r.Waits))
	for _, wait := range r.Waits {
		if wait.Attempt < 1 || wait.Attempt > MaxAttempts || (wait.Kind != "capacity" && wait.Kind != "upstream_429") || wait.ElapsedMS < 0 {
			return invalid()
		}
		key := allocationWaitKey(wait.Attempt, wait.Kind)
		if prev, ok := waits[key]; ok {
			if wait.ElapsedMS > math.MaxInt64-prev {
				return invalid()
			}
		}
		waits[key] += wait.ElapsedMS
	}
	kinds := []string{"capacity", "upstream_429"}
	for attempt := int64(1); attempt <= MaxAttempts; attempt++ {
		for _, kind := range kinds {
			elapsed := waits[allocationWaitKey(attempt, kind)]
			if elapsed != 0 {
				out.Waits = append(out.Waits, AllocationWait{Attempt: attempt, Kind: kind, ElapsedMS: elapsed})
				continue
			}
			// A genuinely recorded zero wait is distinct from an absent bucket.
			for _, wait := range r.Waits {
				if wait.Attempt == attempt && wait.Kind == kind {
					out.Waits = append(out.Waits, AllocationWait{Attempt: attempt, Kind: kind})
					break
				}
			}
		}
	}
	if len(out.Attempts) == 0 {
		out.Attempts = nil
	}
	if len(out.Waits) == 0 {
		out.Waits = nil
	}
	return out, nil
}

func allocationWaitKey(attempt int64, kind string) string {
	return kind + "\x00" + strconv.FormatInt(attempt, 10)
}

// validateStoredAllocationWaitKeys requires canonical top-level keys so
// encoding/json's case-insensitive matching cannot bypass the exact wait-key
// checks. Missing/null elapsed_ms must not become a recorded zero.
func validateStoredAllocationWaitKeys(raw []byte) error {
	var record map[string]json.RawMessage
	if err := json.Unmarshal(raw, &record); err != nil {
		return err
	}
	for key := range record {
		switch key {
		case "version", "sequence", "scope", "state", "reason", "path", "attempts", "waits":
		default:
			return errors.New("allocation record keys invalid")
		}
	}
	rawWaits, ok := record["waits"]
	if !ok || string(rawWaits) == "null" {
		return nil
	}
	var waits []map[string]json.RawMessage
	if err := json.Unmarshal(rawWaits, &waits); err != nil {
		return err
	}
	for _, wait := range waits {
		if len(wait) != 3 {
			return errors.New("allocation wait keys invalid")
		}
		for _, key := range []string{"attempt", "kind", "elapsed_ms"} {
			value, ok := wait[key]
			if !ok || string(value) == "null" {
				return errors.New("allocation wait key missing")
			}
		}
		var elapsed int64
		if err := json.Unmarshal(wait["elapsed_ms"], &elapsed); err != nil {
			return err
		}
	}
	return nil
}

func decodeAllocationRecord(raw string) (AllocationRecord, error) {
	if len(raw) > maxAllocationRecordBytes || jsonstrict.CheckNoDuplicateKeys([]byte(raw)) != nil {
		return AllocationRecord{}, storeErr(CodeSchemaMalformed, "allocation record invalid")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var r AllocationRecord
	if err := dec.Decode(&r); err != nil {
		return AllocationRecord{}, storeErr(CodeSchemaMalformed, "allocation record invalid")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return AllocationRecord{}, storeErr(CodeSchemaMalformed, "allocation record invalid")
	}
	if err := validateStoredAllocationWaitKeys([]byte(raw)); err != nil {
		return AllocationRecord{}, storeErr(CodeSchemaMalformed, "allocation record invalid")
	}
	normalized, err := normalizeAllocationRecord(r)
	if err != nil {
		return AllocationRecord{}, storeErr(CodeSchemaMalformed, "allocation record invalid")
	}
	return normalized, nil
}

func allocationRecordBytes(r AllocationRecord) ([]byte, error) {
	raw, err := json.Marshal(r)
	if err != nil || len(raw) > maxAllocationRecordBytes {
		return nil, storeErr(CodeInvalidInput, "allocation record invalid")
	}
	return raw, nil
}

func allocationRecordsEqual(a, b AllocationRecord) (bool, error) {
	left, err := allocationRecordBytes(a)
	if err != nil {
		return false, err
	}
	right, err := allocationRecordBytes(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(left, right), nil
}

func allocationPathEqual(a, b *AllocationPath) bool {
	return reflect.DeepEqual(a, b)
}

type allocationRowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type allocationRowsQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadAllocationRecordRow(ctx context.Context, q allocationRowQueryer, requestID string) (*AllocationRecord, error) {
	values, err := scanHotRow(q.QueryRowContext(ctx, `SELECT `+hotProjection("request_allocations")+` FROM request_allocations WHERE request_id=?`, requestID), "request_allocations")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record, err := decodeAllocationRecord(values[1].(string))
	if err != nil {
		return nil, err
	}
	return &record, nil
}

func loadAllocationRecords(ctx context.Context, q allocationRowsQueryer, ids []string) (map[string]*AllocationRecord, error) {
	out := make(map[string]*AllocationRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT `+hotProjection("request_allocations")+` FROM request_allocations WHERE request_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer rows.Close()
	for rows.Next() {
		values, err := scanHotRow(rows, "request_allocations")
		if err != nil {
			return nil, err
		}
		record, err := decodeAllocationRecord(values[1].(string))
		if err != nil {
			return nil, err
		}
		recordCopy := record
		out[values[0].(string)] = &recordCopy
	}
	if err := rows.Err(); err != nil {
		return nil, hotWriteError(err)
	}
	return out, nil
}

func (s *Store) RecordAllocation(ctx context.Context, requestID string, r AllocationRecord) error {
	if !validHex(requestID, 32) {
		return storeErr(CodeInvalidInput, "allocation request id invalid")
	}
	record, err := normalizeAllocationRecord(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM request_records WHERE request_id=?`, requestID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storeErr(CodeRequestNotFound, "no request with this id")
		}
		return hotWriteError(err)
	}
	if !validHotField("status", status) {
		return storeErr(CodeSchemaMalformed, "request status invalid")
	}
	if status != "inflight" {
		return nil
	}
	old, err := loadAllocationRecordRow(ctx, tx, requestID)
	if err != nil {
		return err
	}
	// A live flush can never establish the confirmed path. Sequence and
	// supplied-fact replay are checked by the shared merge below.
	if old != nil {
		if old.Sequence < record.Sequence && !allocationPathEqual(old.Path, record.Path) {
			return storeErr(CodeCompletionConflict, "live flush cannot change the confirmed allocation path")
		}
	} else if record.Path != nil {
		return storeErr(CodeCompletionConflict, "live flush cannot confirm an allocation path")
	}
	if err := writeAllocationRecordTx(ctx, tx, requestID, record, false); err != nil {
		return err
	}
	return hotWriteError(tx.Commit())
}

func (s *Store) LoadAllocationRecord(ctx context.Context, requestID string) (*AllocationRecord, error) {
	if !validHex(requestID, 32) {
		return nil, storeErr(CodeInvalidInput, "allocation request id invalid")
	}
	if s.readDB == nil {
		return nil, storeErr(CodeOpenFailed, "store has no dedicated read pool")
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	// The observation and send count are committed together. Read them from
	// one snapshot so a concurrent send cannot look like missing evidence.
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer tx.Rollback()
	return loadAllocationRecordFull(ctx, tx, requestID)
}

// loadAllocationRecordFull assembles the bounded base record with every
// overflow row and the real attempt prefix. Single-request detail needs the
// complete evidence; bulk history/snapshot reads intentionally stay base-only.
func loadAllocationRecordFull(ctx context.Context, q interface {
	allocationRowQueryer
	allocationRowsQueryer
}, requestID string) (*AllocationRecord, error) {
	base, err := loadAllocationRecordRow(ctx, q, requestID)
	if err != nil || base == nil {
		return base, err
	}
	overflow, err := loadAllocationOverflowAll(ctx, q, requestID)
	if err != nil {
		return nil, err
	}
	facts, err := newAllocationFacts(base, overflow)
	if err != nil {
		return nil, err
	}
	var attemptCount int64
	if err := q.QueryRowContext(ctx, `SELECT attempt_count FROM request_records WHERE request_id=?`, requestID).Scan(&attemptCount); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storeErr(CodeSchemaMalformed, "allocation request row missing")
		}
		return nil, hotWriteError(err)
	}
	if attemptCount < 0 || attemptCount > MaxAttempts {
		return nil, storeErr(CodeSchemaMalformed, "attempt count invalid")
	}
	rows, err := loadAllocationAttemptRows(ctx, q, requestID, attemptCount)
	if err != nil {
		return nil, err
	}
	if err := checkAllocationAttemptSnapshots(base, facts, rows); err != nil {
		return nil, err
	}
	if int64(len(rows)) != attemptCount {
		return nil, allocationConflict("the durable attempt prefix changed")
	}
	if base.Scope == "legacy" {
		if err := facts.fillLegacy(rows, attemptCount); err != nil {
			return nil, err
		}
	}
	full := facts.fullRecord(*base)
	normalized, err := normalizeAllocationRecord(full)
	if err != nil {
		return nil, err
	}
	return &normalized, nil
}

func writeAllocationRecordTx(ctx context.Context, tx *sql.Tx, requestID string, r AllocationRecord, terminal bool) error {
	return writeAllocationRecordTxWithAttempt(ctx, tx, requestID, r, terminal, 0)
}

// writeAllocationRecordTxWithAttempt merges the caller's delta with the
// durable facts the store owns. newAttempt names the one current ordinal a
// StartAttempt may introduce; zero means an internal metadata/wait write.
func writeAllocationRecordTxWithAttempt(ctx context.Context, tx *sql.Tx, requestID string, r AllocationRecord, terminal bool, newAttempt int64) error {
	if !validHex(requestID, 32) {
		return storeErr(CodeInvalidInput, "allocation request id invalid")
	}
	record, err := normalizeAllocationRecord(r)
	if err != nil {
		return err
	}
	var status string
	var attemptCount int64
	if err := tx.QueryRowContext(ctx, `SELECT status,attempt_count FROM request_records WHERE request_id=?`, requestID).Scan(&status, &attemptCount); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storeErr(CodeRequestNotFound, "no request with this id")
		}
		return hotWriteError(err)
	}
	if !validHotField("status", status) || attemptCount < 0 || attemptCount > MaxAttempts {
		return storeErr(CodeSchemaMalformed, "request status invalid")
	}
	if !terminal && status != "inflight" {
		return nil
	}
	old, err := loadAllocationRecordRow(ctx, tx, requestID)
	if err != nil {
		return err
	}
	numbers := allocationOverflowNumbers(record)
	if newAttempt > allocationBaseAttempts {
		numbers = append(numbers, newAttempt)
		sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })
	}
	overflow, err := loadAllocationOverflowRows(ctx, tx, requestID, numbers)
	if err != nil {
		return err
	}
	if old != nil {
		if old.Sequence > record.Sequence {
			// An internal metadata/wait no-op may keep the newer flush, but a
			// start attempt is the send permit: committing it without the
			// allocation scope/path it was admitted under would dispatch
			// without durable evidence.
			if newAttempt != 0 {
				return storeErr(CodeCompletionConflict, "attempt allocation observation is stale")
			}
			return nil
		}
		if old.Sequence == record.Sequence {
			if allocationSuppliedFactsMatch(old, overflow, record) {
				return nil
			}
			return storeErr(CodeCompletionConflict, "allocation record conflicts")
		}
		if !terminal && !allocationPathEqual(old.Path, record.Path) {
			return storeErr(CodeCompletionConflict, "transaction cannot change the confirmed allocation path")
		}
	}
	baseLimit := attemptCount
	if old != nil && baseLimit > allocationBaseAttempts {
		baseLimit = allocationBaseAttempts
	}
	rows, err := loadAllocationAttemptRows(ctx, tx, requestID, baseLimit)
	if err != nil {
		return err
	}
	if newAttempt > 0 {
		if newAttempt != attemptCount {
			return storeErr(CodeCompletionConflict, "attempt order invalid")
		}
		row, err := loadAllocationAttemptRow(ctx, tx, requestID, newAttempt)
		if err != nil {
			return err
		}
		rows[newAttempt] = row
	}
	facts, err := newAllocationFacts(old, overflow)
	if err != nil {
		return err
	}
	// The current ordinal is supplied as the caller's one new fact; it must
	// not be pre-filled as legacy before the overlay sees it.
	legacyLimit := baseLimit
	if newAttempt > 0 && newAttempt <= baseLimit {
		legacyLimit = newAttempt - 1
	}
	if err := facts.fillLegacy(rows, legacyLimit); err != nil {
		return err
	}
	if err := facts.overlay(record, attemptCount, newAttempt, rows, newAttempt == 0); err != nil {
		return err
	}
	base, changed, err := facts.record(record)
	if err != nil {
		return err
	}
	return writeAllocationFactsTx(ctx, tx, requestID, base, changed)
}
