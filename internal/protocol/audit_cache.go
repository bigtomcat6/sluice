package protocol

import (
	"context"
	"crypto/sha256"
	"sync"
)

// RequestAuditCache memoizes protocol-level media/privacy inspections for one
// request. A hit requires the exact body bytes, protocol and effective decoded
// size limit; a rewritten failover body or a different bound always recomputes.
// It retains only structural results for rewritten bodies, never their bytes,
// and is safe for concurrent use.
//
// The cache stores no policy. Authorization is always recomputed from the
// caller's frozen policy over the shared structural summary, so two policy
// handles can safely share one request-local memo.
type RequestAuditCache struct {
	mu      sync.Mutex
	entries [8]requestAuditEntry
	next    int
	source  *RequestSnapshot
}

type requestAuditEntry struct {
	id      ID
	limit   int64
	length  int
	digest  [32]byte
	summary MediaSummary
	sealed  bool
	err     error
	valid   bool
}

// NewRequestAuditCache builds an empty request-local audit memo.
func NewRequestAuditCache() *RequestAuditCache {
	return &RequestAuditCache{}
}

// NewAuditCache seeds a request memo with the admitted source's lazy facts.
// The memo uses them only at the snapshot's exact byte identity and bound.
func (s *RequestSnapshot) NewAuditCache() *RequestAuditCache {
	return &RequestAuditCache{source: s}
}

// auditLimit normalizes a zero bound the same way the protocol inspectors do,
// so a memo key always names the effective computation.
func auditLimit(limit int64) int64 {
	if limit <= 0 {
		return maxRequestBytes
	}
	return limit
}

// InspectPrivacy is InspectRequestPrivacyWithin with request-local memoization.
func (c *RequestAuditCache) InspectPrivacy(id ID, body []byte, limit int64) (MediaSummary, bool, error) {
	if c == nil {
		return InspectRequestPrivacyWithin(id, body, limit)
	}
	limit = auditLimit(limit)
	length, digest := len(body), sha256.Sum256(body)
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.source; s != nil && s.id == id && s.limit == limit && s.length == length && s.digest == digest {
		media, err := s.Media()
		if err != nil {
			return MediaSummary{}, false, err
		}
		return media, s.sealed, nil
	}
	for _, entry := range &c.entries {
		// Exact digest, length, protocol and effective bound. A cryptographic
		// collision over the same length is the only theoretical false hit.
		if entry.valid && entry.id == id && entry.limit == limit && entry.length == length && entry.digest == digest {
			return entry.summary, entry.sealed, copyInspectionError(entry.err)
		}
	}
	summary, sealed, err := InspectRequestPrivacyWithin(id, body, limit)
	c.entries[c.next] = requestAuditEntry{
		id: id, limit: limit, length: length, digest: digest,
		summary: summary, sealed: sealed, err: err, valid: true,
	}
	c.next = (c.next + 1) % len(c.entries)
	return summary, sealed, copyInspectionError(err)
}

func copyInspectionError(err error) error {
	if typed, ok := err.(*Error); ok && typed != nil {
		cloned := *typed
		return &cloned
	}
	return err
}

// InspectMedia is InspectRequestMediaWithin with request-local memoization.
func (c *RequestAuditCache) InspectMedia(id ID, body []byte, limit int64) (MediaSummary, error) {
	summary, _, err := c.InspectPrivacy(id, body, limit)
	return summary, err
}

type requestAuditCacheKey struct{}

// WithRequestAuditCache attaches one request-local audit memo to its context.
// Every stage audits the exact bytes it sees rather than a stored source verdict.
func WithRequestAuditCache(ctx context.Context, cache *RequestAuditCache) context.Context {
	if ctx == nil || cache == nil {
		return ctx
	}
	return context.WithValue(ctx, requestAuditCacheKey{}, cache)
}

// RequestAuditCacheFrom returns the request-local audit memo, or nil.
func RequestAuditCacheFrom(ctx context.Context) *RequestAuditCache {
	if ctx == nil {
		return nil
	}
	cache, _ := ctx.Value(requestAuditCacheKey{}).(*RequestAuditCache)
	return cache
}
