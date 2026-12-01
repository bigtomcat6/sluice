package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"sort"
	"strings"

	"sluice/internal/routepolicy"
)

// The prepared journal is the same 64 KiB detail bound as the 011 column. A
// caller cannot hand the store a rule set that could not be journaled later.
const maxAllocationRulesJSONBytes = 64 << 10

// AllocationEpoch is the durable epoch of one allocation group's current
// structural rule set for one endpoint. Epoch is allocated from the persistent
// publication counter and is never reused, including after a committed
// deletion and an identical ID/hash rebuild.
type AllocationEpoch struct {
	EndpointID  string
	GroupID     string
	Fingerprint string
	Epoch       int64
}

// AllocationPublication is one prepared router-document publication: the
// actual private router.json byte digests before and after the write, plus the
// strictly compiled rule identities from the candidate document. The store
// never reads or writes router.json; callers pass the real byte digest.
type AllocationPublication struct {
	BaseDiskRevision      string
	CandidateDiskRevision string
	Rules                 []routepolicy.RuleIdentity
}

type allocationRuleKey struct{ endpointID, groupID string }

func allocationRuleKeyFor(rule routepolicy.RuleIdentity) allocationRuleKey {
	return allocationRuleKey{endpointID: rule.EndpointID, groupID: rule.GroupID}
}

type allocationPublicationRow struct {
	nextEpoch        int64
	active           sql.NullString
	pendingBase      sql.NullString
	pendingCandidate sql.NullString
	pendingRules     sql.NullString
}

func (r allocationPublicationRow) hasPending() bool {
	return r.pendingBase.Valid || r.pendingCandidate.Valid || r.pendingRules.Valid
}

type allocationQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type allocationEpochRowsQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// normalizeAllocationRules validates the complete identity set before any
// durable work and returns a deterministic sorted, duplicate-free copy. It also
// applies the journal's byte bound so a set accepted here can be staged later.
func normalizeAllocationRules(rules []routepolicy.RuleIdentity) ([]routepolicy.RuleIdentity, error) {
	out := make([]routepolicy.RuleIdentity, 0, len(rules))
	seen := make(map[allocationRuleKey]struct{}, len(rules))
	for _, rule := range rules {
		if !configuredIDRE.MatchString(rule.EndpointID) || !configuredIDRE.MatchString(rule.GroupID) || !validHex(rule.Fingerprint, 64) {
			return nil, storeErr(CodeInvalidInput, "allocation rule identity invalid")
		}
		key := allocationRuleKeyFor(rule)
		if _, ok := seen[key]; ok {
			return nil, storeErr(CodeInvalidInput, "allocation rule identity duplicated")
		}
		seen[key] = struct{}{}
		out = append(out, rule)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EndpointID != out[j].EndpointID {
			return out[i].EndpointID < out[j].EndpointID
		}
		return out[i].GroupID < out[j].GroupID
	})
	if _, err := allocationRulesJSON(out); err != nil {
		return nil, err
	}
	return out, nil
}

func allocationRulesJSON(rules []routepolicy.RuleIdentity) ([]byte, error) {
	if rules == nil {
		rules = []routepolicy.RuleIdentity{}
	}
	raw, err := json.Marshal(rules)
	if err != nil || len(raw) > maxAllocationRulesJSONBytes {
		return nil, storeErr(CodeInvalidInput, "allocation rules exceed the prepared journal bound")
	}
	return raw, nil
}

// decodePreparedAllocationRules is the recovery-side counterpart: stored bytes
// are internal evidence, so any malformed, unknown-key, duplicate-key or
// duplicate-identity content is a schema failure rather than caller input.
func decodePreparedAllocationRules(raw string) ([]routepolicy.RuleIdentity, error) {
	if len(raw) > maxAllocationRulesJSONBytes || !validStoredAllocationJSON(raw, true) {
		return nil, storeErr(CodeSchemaMalformed, "prepared allocation rules invalid")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var rules []routepolicy.RuleIdentity
	if err := dec.Decode(&rules); err != nil {
		return nil, storeErr(CodeSchemaMalformed, "prepared allocation rules invalid")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, storeErr(CodeSchemaMalformed, "prepared allocation rules invalid")
	}
	normalized, err := normalizeAllocationRules(rules)
	if err != nil || len(normalized) != len(rules) {
		return nil, storeErr(CodeSchemaMalformed, "prepared allocation rules invalid")
	}
	return normalized, nil
}

func loadAllocationPublication(ctx context.Context, q allocationQueryer) (allocationPublicationRow, error) {
	var row allocationPublicationRow
	err := q.QueryRowContext(ctx, `SELECT next_epoch,active_disk_revision,pending_base_disk_revision,pending_candidate_disk_revision,pending_rules_json FROM allocation_publication WHERE singleton=1`).
		Scan(&row.nextEpoch, &row.active, &row.pendingBase, &row.pendingCandidate, &row.pendingRules)
	if errors.Is(err, sql.ErrNoRows) {
		return row, storeErr(CodeSchemaMalformed, "allocation publication singleton missing")
	}
	if err != nil {
		return row, hotWriteError(err)
	}
	if row.nextEpoch < 1 {
		return row, storeErr(CodeSchemaMalformed, "allocation publication counter invalid")
	}
	if row.active.Valid && !validHex(row.active.String, 64) {
		return row, storeErr(CodeSchemaMalformed, "allocation publication active revision invalid")
	}
	anyPending := row.pendingBase.Valid || row.pendingCandidate.Valid || row.pendingRules.Valid
	allPending := row.pendingBase.Valid && row.pendingCandidate.Valid && row.pendingRules.Valid
	if anyPending != allPending {
		return row, storeErr(CodeSchemaMalformed, "allocation publication journal is partial")
	}
	if row.hasPending() {
		if !validHex(row.pendingBase.String, 64) || !validHex(row.pendingCandidate.String, 64) || row.pendingBase.String == row.pendingCandidate.String {
			return row, storeErr(CodeSchemaMalformed, "allocation publication journal revisions invalid")
		}
	}
	return row, nil
}

func loadAllocationEpochs(ctx context.Context, q allocationEpochRowsQueryer) (map[allocationRuleKey]AllocationEpoch, error) {
	rows, err := q.QueryContext(ctx, `SELECT endpoint_id,group_id,fingerprint,epoch FROM allocation_rule_epochs ORDER BY endpoint_id,group_id`)
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer rows.Close()
	out := make(map[allocationRuleKey]AllocationEpoch)
	for rows.Next() {
		var epoch AllocationEpoch
		if err := rows.Scan(&epoch.EndpointID, &epoch.GroupID, &epoch.Fingerprint, &epoch.Epoch); err != nil {
			return nil, hotWriteError(err)
		}
		if !configuredIDRE.MatchString(epoch.EndpointID) || !configuredIDRE.MatchString(epoch.GroupID) || !validHex(epoch.Fingerprint, 64) || epoch.Epoch < 1 {
			return nil, storeErr(CodeSchemaMalformed, "allocation rule epoch invalid")
		}
		key := allocationRuleKey{endpointID: epoch.EndpointID, groupID: epoch.GroupID}
		if _, ok := out[key]; ok {
			return nil, storeErr(CodeSchemaMalformed, "allocation rule epoch duplicated")
		}
		out[key] = epoch
	}
	if err := rows.Err(); err != nil {
		return nil, hotWriteError(err)
	}
	return out, nil
}

// validateAllocationEpochCounter enforces the durable counter invariant: the
// next epoch must be strictly ahead of every epoch already issued, or a new
// fingerprint could reuse an old value that a stale binding still references.
// MaxInt64 stays the exhaustion sentinel because allocation never issues it.
// A damaged counter is schema corruption, not something to repair or skip.
func validateAllocationEpochCounter(current map[allocationRuleKey]AllocationEpoch, nextEpoch int64) error {
	for _, epoch := range current {
		if nextEpoch <= epoch.Epoch {
			return storeErr(CodeSchemaMalformed, "allocation publication counter is not ahead of current epochs")
		}
	}
	return nil
}

func loadValidatedAllocationEpochs(ctx context.Context, q allocationEpochRowsQueryer, nextEpoch int64) (map[allocationRuleKey]AllocationEpoch, error) {
	current, err := loadAllocationEpochs(ctx, q)
	if err != nil {
		return nil, err
	}
	if err := validateAllocationEpochCounter(current, nextEpoch); err != nil {
		return nil, err
	}
	return current, nil
}

func sortedAllocationEpochs(current map[allocationRuleKey]AllocationEpoch) []AllocationEpoch {
	out := make([]AllocationEpoch, 0, len(current))
	for _, epoch := range current {
		out = append(out, epoch)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EndpointID != out[j].EndpointID {
			return out[i].EndpointID < out[j].EndpointID
		}
		return out[i].GroupID < out[j].GroupID
	})
	return out
}

func allocationRuleSetsEqual(a, b []routepolicy.RuleIdentity) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func allocationRulesMatchEpochs(rules []routepolicy.RuleIdentity, current map[allocationRuleKey]AllocationEpoch) bool {
	if len(rules) != len(current) {
		return false
	}
	for _, rule := range rules {
		epoch, ok := current[allocationRuleKeyFor(rule)]
		if !ok || epoch.Fingerprint != rule.Fingerprint {
			return false
		}
	}
	return true
}

// applyAllocationRuleSet preserves unchanged epochs, allocates fresh epochs for
// new or materially changed rules, and deletes rules absent from the current
// set. All checks happen before any write so an exhausted counter leaves no
// partial rows. The returned nextEpoch is the persisted next value.
func applyAllocationRuleSet(ctx context.Context, tx *sql.Tx, current map[allocationRuleKey]AllocationEpoch, desired []routepolicy.RuleIdentity, nextEpoch int64) ([]AllocationEpoch, int64, error) {
	needed := int64(0)
	for _, rule := range desired {
		if existing, ok := current[allocationRuleKeyFor(rule)]; !ok || existing.Fingerprint != rule.Fingerprint {
			needed++
		}
	}
	// The counter is "next to allocate". The largest representable value is
	// reserved as exhausted because a successful allocation must advance the
	// stored counter, and no value above math.MaxInt64 can represent that.
	if needed > 0 && (nextEpoch < 1 || nextEpoch > math.MaxInt64-needed) {
		return nil, 0, storeErr(CodeCompletionConflict, "allocation epoch sequence exhausted")
	}

	out := make([]AllocationEpoch, 0, len(desired))
	desiredKeys := make(map[allocationRuleKey]struct{}, len(desired))
	writes := make([]AllocationEpoch, 0, needed)
	next := nextEpoch
	for _, rule := range desired {
		key := allocationRuleKeyFor(rule)
		desiredKeys[key] = struct{}{}
		if existing, ok := current[key]; ok && existing.Fingerprint == rule.Fingerprint {
			out = append(out, existing)
			continue
		}
		epoch := AllocationEpoch{EndpointID: rule.EndpointID, GroupID: rule.GroupID, Fingerprint: rule.Fingerprint, Epoch: next}
		next++
		writes = append(writes, epoch)
		out = append(out, epoch)
	}
	for key := range current {
		if _, ok := desiredKeys[key]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM allocation_rule_epochs WHERE endpoint_id=? AND group_id=?`, key.endpointID, key.groupID); err != nil {
			return nil, 0, hotWriteError(err)
		}
	}
	for _, epoch := range writes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO allocation_rule_epochs(endpoint_id,group_id,fingerprint,epoch) VALUES(?,?,?,?) ON CONFLICT(endpoint_id,group_id) DO UPDATE SET fingerprint=excluded.fingerprint,epoch=excluded.epoch`,
			epoch.EndpointID, epoch.GroupID, epoch.Fingerprint, epoch.Epoch); err != nil {
			return nil, 0, hotWriteError(err)
		}
	}
	return out, next, nil
}

func updateAllocationPublication(ctx context.Context, tx *sql.Tx, statement string, args ...any) error {
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return hotWriteError(err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return hotWriteError(err)
	}
	if rows != 1 {
		return storeErr(CodeSchemaMalformed, "allocation publication singleton missing")
	}
	return nil
}

// StageAllocationRules persists the prepared base/candidate revision pair and
// the strictly compiled candidate rules. While that journal is pending, further
// staging and allocation CAS reads must treat the publication as unsettled;
// a second stage is refused rather than overwritten.
func (s *Store) StageAllocationRules(ctx context.Context, p AllocationPublication) error {
	if !validHex(p.BaseDiskRevision, 64) || !validHex(p.CandidateDiskRevision, 64) || p.BaseDiskRevision == p.CandidateDiskRevision {
		return storeErr(CodeInvalidInput, "allocation publication revisions invalid")
	}
	rules, err := normalizeAllocationRules(p.Rules)
	if err != nil {
		return err
	}
	raw, err := allocationRulesJSON(rules)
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
	publication, err := loadAllocationPublication(ctx, tx)
	if err != nil {
		return err
	}
	// A damaged counter must not create a journal that could only be resolved
	// by reissuing an epoch.
	if _, err := loadValidatedAllocationEpochs(ctx, tx, publication.nextEpoch); err != nil {
		return err
	}
	if publication.hasPending() {
		return storeErr(CodeCompletionConflict, "allocation publication journal already pending")
	}
	if !publication.active.Valid {
		return storeErr(CodeCompletionConflict, "allocation publication has no active disk revision")
	}
	if publication.active.String != p.BaseDiskRevision {
		return storeErr(CodeCompletionConflict, "allocation publication base is stale")
	}
	if err := updateAllocationPublication(ctx, tx,
		`UPDATE allocation_publication SET pending_base_disk_revision=?,pending_candidate_disk_revision=?,pending_rules_json=? WHERE singleton=1`,
		p.BaseDiskRevision, p.CandidateDiskRevision, string(raw)); err != nil {
		return err
	}
	return hotWriteError(tx.Commit())
}

// ResolveAllocationRules reconciles the durable epoch set with the actual
// router.json byte digest and the rules compiled from that same document. A
// prepared journal is withdrawn only when diskRevision is its base, activated
// only when it is its candidate and the rules match exactly, and otherwise left
// pending with an explicit error. With no journal, the strictly compiled
// current set is reconciled directly; unchanged fingerprints keep their epoch.
func (s *Store) ResolveAllocationRules(ctx context.Context, diskRevision string, rules []routepolicy.RuleIdentity) ([]AllocationEpoch, error) {
	if !validHex(diskRevision, 64) {
		return nil, storeErr(CodeInvalidInput, "allocation disk revision invalid")
	}
	normalized, err := normalizeAllocationRules(rules)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, attemptWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, hotWriteError(err)
	}
	defer tx.Rollback()
	publication, err := loadAllocationPublication(ctx, tx)
	if err != nil {
		return nil, err
	}
	if publication.hasPending() {
		return resolvePreparedAllocationRules(ctx, tx, publication, diskRevision, normalized)
	}
	return resolveCurrentAllocationRules(ctx, tx, publication, diskRevision, normalized)
}

func resolvePreparedAllocationRules(ctx context.Context, tx *sql.Tx, publication allocationPublicationRow, diskRevision string, rules []routepolicy.RuleIdentity) ([]AllocationEpoch, error) {
	if !publication.active.Valid || publication.active.String != publication.pendingBase.String {
		return nil, storeErr(CodeCompletionConflict, "allocation publication prepared base is not active")
	}
	current, err := loadValidatedAllocationEpochs(ctx, tx, publication.nextEpoch)
	if err != nil {
		return nil, err
	}
	switch diskRevision {
	case publication.pendingBase.String:
		// The file was never replaced (or is provably still the old bytes):
		// withdraw the candidate without consuming epochs. The supplied rules
		// belong to the base document, so they must match the current epochs;
		// the prepared candidate is discarded, not accepted, so a corrupt
		// candidate payload cannot block recovery to the base revision.
		if !allocationRulesMatchEpochs(rules, current) {
			return nil, storeErr(CodeCompletionConflict, "allocation base rules do not match current epochs")
		}
		if err := updateAllocationPublication(ctx, tx,
			`UPDATE allocation_publication SET pending_base_disk_revision=NULL,pending_candidate_disk_revision=NULL,pending_rules_json=NULL WHERE singleton=1`); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, hotWriteError(err)
		}
		return sortedAllocationEpochs(current), nil
	case publication.pendingCandidate.String:
		pendingRules, err := decodePreparedAllocationRules(publication.pendingRules.String)
		if err != nil {
			return nil, err
		}
		if !allocationRuleSetsEqual(rules, pendingRules) {
			return nil, storeErr(CodeCompletionConflict, "allocation candidate rules do not match the prepared publication")
		}
		epochs, nextEpoch, err := applyAllocationRuleSet(ctx, tx, current, rules, publication.nextEpoch)
		if err != nil {
			return nil, err
		}
		if err := updateAllocationPublication(ctx, tx,
			`UPDATE allocation_publication SET next_epoch=?,active_disk_revision=?,pending_base_disk_revision=NULL,pending_candidate_disk_revision=NULL,pending_rules_json=NULL WHERE singleton=1`,
			nextEpoch, diskRevision); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, hotWriteError(err)
		}
		return epochs, nil
	default:
		return nil, storeErr(CodeCompletionConflict, "allocation disk revision does not match the prepared publication")
	}
}

func resolveCurrentAllocationRules(ctx context.Context, tx *sql.Tx, publication allocationPublicationRow, diskRevision string, rules []routepolicy.RuleIdentity) ([]AllocationEpoch, error) {
	current, err := loadValidatedAllocationEpochs(ctx, tx, publication.nextEpoch)
	if err != nil {
		return nil, err
	}
	if publication.active.Valid {
		if publication.active.String == diskRevision {
			// The same document bytes must compile to the same structural
			// identities. A different set means this is not a truthful
			// reconciliation of the active disk revision.
			if !allocationRulesMatchEpochs(rules, current) {
				return nil, storeErr(CodeCompletionConflict, "allocation active disk rules do not match current epochs")
			}
			return sortedAllocationEpochs(current), nil
		}
	} else if len(current) != 0 {
		// Current epoch rows without an active revision can only be a damaged
		// intermediate state; do not guess which disk revision produced them.
		return nil, storeErr(CodeSchemaMalformed, "allocation rule epochs exist without an active disk revision")
	}
	epochs, nextEpoch, err := applyAllocationRuleSet(ctx, tx, current, rules, publication.nextEpoch)
	if err != nil {
		return nil, err
	}
	if err := updateAllocationPublication(ctx, tx,
		`UPDATE allocation_publication SET next_epoch=?,active_disk_revision=?,pending_base_disk_revision=NULL,pending_candidate_disk_revision=NULL,pending_rules_json=NULL WHERE singleton=1`,
		nextEpoch, diskRevision); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, hotWriteError(err)
	}
	return epochs, nil
}
