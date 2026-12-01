package privacy

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Production memory limits from the approved design. These are budgets for
// stored payloads, not a promise about process RSS: the runtime, indexes, and
// fixed buffers are measured separately during performance acceptance.
const (
	productionIdlePartitions = 256
	productionIdleValues     = 200_000
	productionIdleBytes      = 64 << 20
	productionIdleTTL        = 30 * time.Minute
	productionActiveBytes    = 64 << 20

	// mappingEntryOverhead is the minimum per-entry cost in addition to the
	// original, replacement, and kind bytes. It is charged before allocation.
	mappingEntryOverhead = 128
)

// MemoryLimits bounds the idle session detector state and all active request
// mappings. Zero values select the production defaults. Tests may use smaller
// budgets. The clock seam is private and instance-scoped; there are no timers
// or package-global clocks.
type MemoryLimits struct {
	IdleMaxPartitions int
	IdleMaxValues     int
	IdleBytes         int64
	IdleTTL           time.Duration
	ActiveBytes       int64

	now func() time.Time
}

// DefaultMemoryLimits returns the approved production budgets.
func DefaultMemoryLimits() MemoryLimits {
	return MemoryLimits{
		IdleMaxPartitions: productionIdlePartitions,
		IdleMaxValues:     productionIdleValues,
		IdleBytes:         productionIdleBytes,
		IdleTTL:           productionIdleTTL,
		ActiveBytes:       productionActiveBytes,
		now:               time.Now,
	}
}

func (l MemoryLimits) normalized() MemoryLimits {
	defaults := DefaultMemoryLimits()
	if l.IdleMaxPartitions <= 0 {
		l.IdleMaxPartitions = defaults.IdleMaxPartitions
	}
	if l.IdleMaxValues <= 0 {
		l.IdleMaxValues = defaults.IdleMaxValues
	}
	if l.IdleBytes <= 0 {
		l.IdleBytes = defaults.IdleBytes
	}
	if l.IdleTTL <= 0 {
		l.IdleTTL = defaults.IdleTTL
	}
	if l.ActiveBytes <= 0 {
		l.ActiveBytes = defaults.ActiveBytes
	}
	if l.now == nil {
		l.now = time.Now
	}
	return l
}

type mappingEntry struct {
	kind        string
	value       string
	replacement string
	size        int64
}

func mappingEntrySize(kind, value, replacement string) int64 {
	return int64(len(kind)+len(value)+len(replacement)) + mappingEntryOverhead
}

// newMappingEntry owns exact-sized copies of caller strings. A short substring
// of a large body must not retain that body after the capacity preflight.
func newMappingEntry(kind, value, replacement string) *mappingEntry {
	kind = strings.Clone(kind)
	value = strings.Clone(value)
	return &mappingEntry{
		kind:        kind,
		value:       value,
		replacement: replacement,
		size:        mappingEntrySize(kind, value, replacement),
	}
}

type idlePartition struct {
	session  string
	entries  map[string]*mappingEntry
	known    *knownIndex
	bytes    int64
	lastUsed time.Time
}

// Begin freezes one request against the current policy. Known values are read
// live from their budgeted idle partition under the same store mutex, so a
// lease never takes an uncharged copy of history. LinkID is metadata only and
// cannot break same-SessionHMAC continuity.
func (s *TokenStore) Begin(scope Scope, p Policy) (*MappingLease, error) {
	return s.beginContext(context.Background(), scope, p)
}

func (s *TokenStore) beginContext(ctx context.Context, scope Scope, p Policy) (*MappingLease, error) {
	if s == nil || s.tokenStoreState == nil || p.data == nil {
		return nil, unavailableError()
	}
	if err := s.mu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	if s.destroyed {
		return nil, unavailableError()
	}
	now := s.limits.now()
	s.expireLocked(now)

	session := strings.Clone(scope.SessionHMAC)
	scope = Scope{SessionHMAC: session, LinkID: strings.Clone(scope.LinkID)}
	lease := &MappingLease{mappingLeaseState: &mappingLeaseState{
		store:     s,
		scope:     scope,
		policy:    p,
		mappings:  make(map[string]*mappingEntry),
		published: make(map[string]bool),
		known:     newKnownIndex(),
	}}
	if partition := s.partitions[session]; partition != nil {
		partition.lastUsed = now
	}
	return lease, nil
}

func (s *TokenStore) expireLocked(now time.Time) {
	if len(s.partitions) == 0 {
		return
	}
	ttl := s.limits.IdleTTL
	var expired []string
	for session, partition := range s.partitions {
		if !now.Before(partition.lastUsed.Add(ttl)) {
			expired = append(expired, session)
		}
	}
	for _, session := range expired {
		s.removePartitionLocked(session)
	}
}

func (s *TokenStore) removePartitionLocked(session string) {
	partition := s.partitions[session]
	if partition == nil {
		return
	}
	for replacement, entry := range partition.entries {
		s.idleValues--
		s.idleBytes -= entry.size
		s.releaseTokenLocked(replacement)
	}
	delete(s.partitions, session)
}

// publishIdleLocked adds the not-yet-published lease mappings to the session's
// idle partition. Capacity is planned before any mutation. Other idle
// partitions are LRU candidates; if the plan must evict this session's target
// partition, every pending value is re-planned for insertion. Active lease
// mappings are never eviction candidates.
func (s *TokenStore) publishIdleLocked(session string, entries []*mappingEntry, now time.Time) error {
	s.expireLocked(now)
	target := s.partitions[session]

	pending := make([]*mappingEntry, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if _, ok := seen[entry.replacement]; ok {
			continue
		}
		seen[entry.replacement] = struct{}{}
		pending = append(pending, entry)
	}
	if len(pending) == 0 {
		if target != nil {
			target.lastUsed = now
		}
		return nil
	}

	partitions := make([]*idlePartition, 0, len(s.partitions))
	for _, partition := range s.partitions {
		if partition != target {
			partitions = append(partitions, partition)
		}
	}
	sort.Slice(partitions, func(i, j int) bool {
		if partitions[i].lastUsed.Equal(partitions[j].lastUsed) {
			return partitions[i].session < partitions[j].session
		}
		return partitions[i].lastUsed.Before(partitions[j].lastUsed)
	})

	if plan, ok := s.planIdlePublishLocked(target, false, pending, partitions); ok {
		return s.applyIdlePublishLocked(session, target, plan, now)
	}
	if target != nil {
		if plan, ok := s.planIdlePublishLocked(target, true, pending, partitions); ok {
			return s.applyIdlePublishLocked(session, target, plan, now)
		}
	}
	return unavailableError()
}

type idlePublishPlan struct {
	victims     []string
	additions   []*mappingEntry
	evictTarget bool
}

// planIdlePublishLocked simulates one complete plan. When target survives,
// pending values already in it are not billed twice. When target is evicted,
// all pending values are additions and the target's old entries are removed
// from the projection before the same capacity check runs.
func (s *TokenStore) planIdlePublishLocked(target *idlePartition, evictTarget bool, pending []*mappingEntry, others []*idlePartition) (idlePublishPlan, bool) {
	additions := make([]*mappingEntry, 0, len(pending))
	if !evictTarget && target != nil {
		for _, entry := range pending {
			if _, exists := target.entries[entry.replacement]; exists {
				continue
			}
			additions = append(additions, entry)
		}
	} else {
		additions = append(additions, pending...)
	}

	projectedPartitions := len(s.partitions)
	projectedValues := s.idleValues
	projectedBytes := s.idleBytes
	needPartition := 0
	if target == nil {
		needPartition = 1
	}
	if evictTarget {
		projectedPartitions--
		projectedValues -= len(target.entries)
		projectedBytes -= target.bytes
		needPartition = 1
	}
	var addedBytes int64
	for _, entry := range additions {
		addedBytes += entry.size
	}
	fits := func() bool {
		return projectedPartitions+needPartition <= s.limits.IdleMaxPartitions &&
			projectedValues+len(additions) <= s.limits.IdleMaxValues &&
			projectedBytes+addedBytes <= s.limits.IdleBytes
	}
	if fits() {
		return idlePublishPlan{additions: additions, evictTarget: evictTarget}, true
	}
	victims := make([]string, 0, len(others))
	for _, partition := range others {
		victims = append(victims, partition.session)
		projectedPartitions--
		projectedValues -= len(partition.entries)
		projectedBytes -= partition.bytes
		if fits() {
			return idlePublishPlan{victims: victims, additions: additions, evictTarget: evictTarget}, true
		}
	}
	return idlePublishPlan{}, false
}

func (s *TokenStore) applyIdlePublishLocked(session string, target *idlePartition, plan idlePublishPlan, now time.Time) error {
	// Validate canonical bindings before any eviction or insertion. Mismatches
	// are rejected by Replace and must never be repaired after mutation.
	for _, pending := range plan.additions {
		if existing, ok := s.tokens[pending.replacement]; ok &&
			(existing.kind != pending.kind || existing.value != pending.value) {
			return unavailableError()
		}
	}
	for _, victim := range plan.victims {
		s.removePartitionLocked(victim)
	}
	if plan.evictTarget {
		s.removePartitionLocked(session)
	}
	if target == nil || plan.evictTarget {
		target = &idlePartition{
			session: session,
			entries: make(map[string]*mappingEntry),
			known:   newKnownIndex(),
		}
		s.partitions[session] = target
	}
	for _, pending := range plan.additions {
		if _, exists := target.entries[pending.replacement]; exists {
			continue
		}
		entry := s.retainTokenLocked(pending.replacement, pending)
		target.entries[entry.replacement] = entry
		target.bytes += entry.size
		s.idleValues++
		s.idleBytes += entry.size
		target.known.add(entry.kind, entry.value)
	}
	target.lastUsed = now
	return nil
}

// retainTokenLocked returns the canonical immutable entry for a binding and
// increments its reference count. Replace validates a mismatched binding
// before calling; publish validates all additions before mutation.
func (s *TokenStore) retainTokenLocked(replacement string, entry *mappingEntry) *mappingEntry {
	if existing, ok := s.tokens[replacement]; ok {
		if existing.kind != entry.kind || existing.value != entry.value {
			return nil
		}
		s.tokenRefs[replacement]++
		return existing
	}
	s.tokens[replacement] = entry
	s.tokenRefs[replacement] = 1
	return entry
}

func (s *TokenStore) releaseTokenLocked(replacement string) {
	refs := s.tokenRefs[replacement] - 1
	if refs > 0 {
		s.tokenRefs[replacement] = refs
		return
	}
	delete(s.tokenRefs, replacement)
	delete(s.tokens, replacement)
}

// Capture is an immutable, request-scoped view of originals by the hit IDs
// that this request created. It never resolves a replacement and never holds
// a session partition, lease, or store. Its JSON form is rejected.
type Capture struct {
	values map[string]string
	size   int
}

var errCaptureNotSerializable = errors.New("privacy Capture cannot be serialized")

func newCapture(valuesByHit map[string]string) Capture {
	if len(valuesByHit) == 0 {
		return Capture{}
	}
	values := make(map[string]string, len(valuesByHit))
	size := 0
	for hitID, value := range valuesByHit {
		if hitID == "" {
			continue
		}
		// Own exact-sized copies: a hit ID or value may be a short view
		// into a larger body that must not outlive this request.
		hitID = strings.Clone(hitID)
		value = strings.Clone(value)
		values[hitID] = value
		size += len(hitID) + len(value)
	}
	if len(values) == 0 {
		return Capture{}
	}
	return Capture{values: values, size: size}
}

// SizeBytes is the payload size of the bound hit IDs and originals.
func (c Capture) SizeBytes() int { return c.size }

// Len is the number of bindings, for callers budgeting an independent clone's
// map bookkeeping as well as its payload. It exposes no originals or hit IDs.
func (c Capture) Len() int { return len(c.values) }

// Clone returns an independent, bounded copy. A failed budget check returns
// the zero Capture so no partial or hidden state escapes.
func (c Capture) Clone(maxBytes int) (Capture, bool) {
	if maxBytes < 0 || c.size > maxBytes {
		return Capture{}, false
	}
	if len(c.values) == 0 {
		return Capture{}, true
	}
	values := make(map[string]string, len(c.values))
	for hitID, value := range c.values {
		values[strings.Clone(hitID)] = strings.Clone(value)
	}
	return Capture{values: values, size: c.size}, true
}

// Reveal looks up only a hit ID bound by this capture. Arbitrary placeholders
// and IDs from another record return false.
func (c Capture) Reveal(hitID string) (string, bool) {
	value, ok := c.values[hitID]
	return value, ok
}

func (c Capture) String() string {
	return fmt.Sprintf("privacy.Capture{hits:%d bytes:%d}", len(c.values), c.size)
}

func (c Capture) GoString() string { return c.String() }

// MarshalJSON rejects the object rather than emitting any raw value.
func (c Capture) MarshalJSON() ([]byte, error) {
	return nil, errCaptureNotSerializable
}
