package pii

import (
	"time"

	"sluice/internal/privacy/pii/guard"
)

// A long text that was only partly read is not a detection result: it must never
// enter the whole-text cache or be returned to a caller. It is still useful
// work, though. If a saturated detector or the request's preparation budget
// interrupts the scan, the next identical request can start at the first
// unfinished piece instead of reading the whole prefix again. The retained
// prefix is memory-only and bounded. It is keyed by the same derived cache key
// and the text's own HMAC, so no caller text is retained, and it lives inside
// the detection cache's key scope, so a reset, removal or detector identity
// change clears it with the whole-text entries.
const (
	// guardProgressMaxEntries bounds how many distinct unfinished texts keep a
	// prefix. A retry usually arrives within seconds; older entries are only
	// useful when a slow client retries much later.
	guardProgressMaxEntries = 4096
	// guardProgressMaxBytes bounds the charged prefixes. The charge is the
	// retained offsets, labels and scores, never the caller's text.
	guardProgressMaxBytes = 8 << 20
	// guardProgressTTL drops a prefix that no attempt refreshed, so an
	// interrupted scan cannot keep private-data positions in memory forever.
	guardProgressTTL = 10 * time.Minute
	// guardProgressEntryCharge is the map/node/bookkeeping charge: the read
	// offsets, expiry, recency and slice header of one prefix.
	guardProgressEntryCharge = 96
	// guardProgressTextKeyCharge is the retained text HMAC.
	guardProgressTextKeyCharge = 32
	// guardProgressSpanCharge is one retained raw reading: two offsets, a score,
	// the label header and its own slice share.
	guardProgressSpanCharge = 48
)

// guardProgress is the validated, unfinished prefix of one text: how far the
// planned pieces covered, the published label readings collected so far, and how
// many pieces carried an actionable reading (the merge decision input).
type guardProgress struct {
	read  int
	reads int
	spans []guard.Span
}

// guardProgressNode is one bounded, expiring prefix in the store.
type guardProgressNode struct {
	progress guardProgress
	used     uint64
	expires  time.Time
}

// guardProgressStore is the bounded, expiring, memory-only piece progress store.
// Its caller serializes every method under the owning detection cache's lock,
// like the whole-text entry map; it owns no lock itself. Expiry is enforced on
// every access and by the cache owner's own timer, so an idle cache drops its
// prefixes at the TTL without any request activity.
type guardProgressStore struct {
	entries map[[32]byte]*guardProgressNode
	bytes   int64
	used    uint64

	maxEntries int
	maxBytes   int64
	ttl        time.Duration
	now        func() time.Time
}

func newGuardProgressStore() *guardProgressStore {
	return &guardProgressStore{
		entries:    make(map[[32]byte]*guardProgressNode),
		maxEntries: guardProgressMaxEntries,
		maxBytes:   guardProgressMaxBytes,
		ttl:        guardProgressTTL,
		now:        time.Now,
	}
}

// reset drops every retained prefix. It keeps the configured bounds and clock so
// a test or a later request sees the same store settings.
func (s *guardProgressStore) reset() {
	if s == nil {
		return
	}
	s.entries = make(map[[32]byte]*guardProgressNode)
	s.bytes = 0
	s.used = 0
}

// lookup returns a copy of one prefix, or false when absent or expired. The copy
// is required: the resuming job later merges its accumulated readings in place.
func (s *guardProgressStore) lookup(key [32]byte) (guardProgress, bool) {
	if s == nil {
		return guardProgress{}, false
	}
	node := s.entries[key]
	if node == nil {
		return guardProgress{}, false
	}
	if !s.now().Before(node.expires) {
		s.remove(key, node)
		return guardProgress{}, false
	}
	s.used++
	node.used = s.used
	out := node.progress
	out.spans = append([]guard.Span(nil), node.progress.spans...)
	return out, true
}

// peek returns only one prefix's read offset, or zero when absent or expired.
// It does not refresh recency or refresh the entry: it is the scheduling-only
// read, and must not make a queue refresh keep an entry alive or observe a
// prefix that expires before its own turn.
func (s *guardProgressStore) peek(key [32]byte) int {
	if s == nil {
		return 0
	}
	node := s.entries[key]
	if node == nil || !s.now().Before(node.expires) {
		return 0
	}
	return node.progress.read
}

// nextExpiry reports the earliest retained expiry, or false when the store is
// empty. It is read by the cache owner to arm the one expiry timer.
func (s *guardProgressStore) nextExpiry() (time.Time, bool) {
	if s == nil || len(s.entries) == 0 {
		return time.Time{}, false
	}
	var next time.Time
	for _, node := range s.entries {
		if next.IsZero() || node.expires.Before(next) {
			next = node.expires
		}
	}
	return next, true
}

// put records one prefix, refreshing its expiry and evicting the least recently
// used entries when either bound is exceeded. An entry whose own charge exceeds
// the byte bound is not retained: the caller re-reads that text instead.
func (s *guardProgressStore) put(key [32]byte, progress guardProgress) {
	if s == nil || progress.read <= 0 {
		return
	}
	now := s.now()
	s.purgeExpired(now)
	cost := guardProgressCost(progress)
	if cost > s.maxBytes {
		s.forget(key)
		return
	}
	s.used++
	if node := s.entries[key]; node != nil {
		s.bytes -= guardProgressCost(node.progress)
		node.progress = cloneGuardProgress(progress)
		node.used = s.used
		node.expires = now.Add(s.ttl)
		s.bytes += cost
	} else {
		s.entries[key] = &guardProgressNode{
			progress: cloneGuardProgress(progress),
			used:     s.used,
			expires:  now.Add(s.ttl),
		}
		s.bytes += cost
	}
	for len(s.entries) > s.maxEntries || s.bytes > s.maxBytes {
		if !s.evictOldest() {
			return
		}
	}
}

// forget drops one text's prefix, for example once its whole result is known.
func (s *guardProgressStore) forget(key [32]byte) {
	if s == nil {
		return
	}
	if node := s.entries[key]; node != nil {
		s.remove(key, node)
	}
}

func (s *guardProgressStore) remove(key [32]byte, node *guardProgressNode) {
	delete(s.entries, key)
	s.bytes -= guardProgressCost(node.progress)
}

// purgeExpired drops every prefix that no attempt refreshed within the TTL.
func (s *guardProgressStore) purgeExpired(now time.Time) {
	for key, node := range s.entries {
		if !now.Before(node.expires) {
			s.remove(key, node)
		}
	}
}

// evictOldest removes one least recently used prefix. The store is small
// (guardProgressMaxEntries), so the scan is cheaper than a second linked list.
func (s *guardProgressStore) evictOldest() bool {
	var oldest [32]byte
	var node *guardProgressNode
	for key, candidate := range s.entries {
		if node == nil || candidate.used < node.used {
			oldest, node = key, candidate
		}
	}
	if node == nil {
		return false
	}
	s.remove(oldest, node)
	return true
}

func cloneGuardProgress(progress guardProgress) guardProgress {
	progress.spans = append([]guard.Span(nil), progress.spans...)
	return progress
}

func guardProgressCost(progress guardProgress) int64 {
	cost := int64(guardProgressEntryCharge + guardProgressTextKeyCharge + 16)
	for _, span := range progress.spans {
		cost += guardProgressSpanCharge + int64(len(span.Label))
	}
	return cost
}
