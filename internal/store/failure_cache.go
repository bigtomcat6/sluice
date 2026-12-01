package store

import (
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Recent upstream failure messages are a detail-only, memory-only observation.
// They are never persisted, snapshotted, logged or written to diagnostics.
const (
	MaxUpstreamFailures            = 200
	MaxUpstreamFailureMessageBytes = 2048
	UpstreamFailureTTL             = 14 * 24 * time.Hour
	maxUpstreamFailureTotalBytes   = 400 << 10
)

// UpstreamFailure is the sanitized original error message of one failed
// attempt. Truncated reports that the stored text was cut to the fixed bound.
type UpstreamFailure struct {
	Message   string
	Truncated bool
}

type upstreamFailureKey struct {
	requestID string
	attempt   int64
}

type upstreamFailureEntry struct {
	key   upstreamFailureKey
	value UpstreamFailure
	atMS  int64
	bytes int
}

// failureCache is a bounded FIFO of recent failure messages. It is owned by
// Store, guarded by one mutex, and cleared when the store closes.
type failureCache struct {
	mu      sync.Mutex
	entries map[upstreamFailureKey]*upstreamFailureEntry
	order   []*upstreamFailureEntry
	bytes   int
}

func newFailureCache() *failureCache {
	return &failureCache{entries: make(map[upstreamFailureKey]*upstreamFailureEntry, MaxUpstreamFailures)}
}

// record stores the first observation for one request attempt. A duplicate key
// keeps the original observation so an idempotent retry cannot replace a real
// failure with a later empty or different write. Oldest entries are evicted on
// the count and total-byte bounds; expired entries are pruned first.
func (c *failureCache) record(nowMS int64, requestID string, attempt int64, value UpstreamFailure) bool {
	if c == nil || !validHex(requestID, 32) || attempt < 1 || attempt > MaxAttempts || value.Message == "" || len(value.Message) > MaxUpstreamFailureMessageBytes || !utf8.ValidString(value.Message) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(nowMS)
	key := upstreamFailureKey{requestID: requestID, attempt: attempt}
	if _, exists := c.entries[key]; exists {
		return true
	}
	// A bounded slice may still point into an entire upstream frame allocation.
	value.Message = strings.Clone(value.Message)
	entry := &upstreamFailureEntry{key: key, value: value, atMS: nowMS, bytes: len(value.Message)}
	for len(c.order) >= MaxUpstreamFailures {
		c.evictOldestLocked()
	}
	for c.bytes+entry.bytes > maxUpstreamFailureTotalBytes && len(c.order) > 0 {
		c.evictOldestLocked()
	}
	c.entries[key] = entry
	c.order = append(c.order, entry)
	c.bytes += entry.bytes
	return true
}

// read returns one live observation. Reading never refreshes its collection
// time; an entry older than the fixed TTL is expired and dropped.
func (c *failureCache) read(nowMS int64, requestID string, attempt int64) (UpstreamFailure, bool) {
	if c == nil || !validHex(requestID, 32) || attempt < 1 || attempt > MaxAttempts {
		return UpstreamFailure{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := upstreamFailureKey{requestID: requestID, attempt: attempt}
	entry, exists := c.entries[key]
	if !exists {
		return UpstreamFailure{}, false
	}
	if expiredLocked(entry, nowMS) {
		c.removeLocked(entry)
		return UpstreamFailure{}, false
	}
	return entry.value, true
}

func (c *failureCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
	for i := range c.order {
		c.order[i] = nil
	}
	c.order = c.order[:0]
	c.bytes = 0
}

func (c *failureCache) pruneLocked(nowMS int64) {
	for i := 0; i < len(c.order); {
		if expiredLocked(c.order[i], nowMS) {
			c.removeLocked(c.order[i])
			continue
		}
		i++
	}
}

func expiredLocked(entry *upstreamFailureEntry, nowMS int64) bool {
	if entry == nil {
		return true
	}
	age := nowMS - entry.atMS
	return age >= UpstreamFailureTTL.Milliseconds()
}

func (c *failureCache) evictOldestLocked() {
	if len(c.order) == 0 {
		return
	}
	c.removeLocked(c.order[0])
}

func (c *failureCache) removeLocked(entry *upstreamFailureEntry) {
	if entry == nil {
		return
	}
	if current, exists := c.entries[entry.key]; !exists || current != entry {
		return
	}
	delete(c.entries, entry.key)
	for i, candidate := range c.order {
		if candidate == entry {
			copy(c.order[i:], c.order[i+1:])
			c.order[len(c.order)-1] = nil
			c.order = c.order[:len(c.order)-1]
			break
		}
	}
	c.bytes -= entry.bytes
}

// RecordUpstreamFailure stores one already-sanitized failure message for a
// server-side history request/attempt pair. It is memory-only and bounded.
func (s *Store) RecordUpstreamFailure(requestID string, attempt int64, value UpstreamFailure) bool {
	if s == nil || s.failures == nil {
		return false
	}
	return s.failures.record(s.nowMS(), requestID, attempt, value)
}

// UpstreamFailure returns the live detail-only failure message for one server
// history attempt. Reading never extends its TTL.
func (s *Store) UpstreamFailure(requestID string, attempt int64) (UpstreamFailure, bool) {
	if s == nil || s.failures == nil {
		return UpstreamFailure{}, false
	}
	return s.failures.read(s.nowMS(), requestID, attempt)
}
