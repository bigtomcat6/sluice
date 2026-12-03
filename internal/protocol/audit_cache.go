package protocol

import (
	"context"
	"crypto/sha256"
)

// RequestAuditCache memoizes protocol-level media/privacy inspections for one
// request. A hit requires the exact body bytes, protocol and effective decoded
// size limit; a rewritten failover body or a different bound always recomputes.
// It retains only structural facts (a content digest, the small MediaSummary and
// the typed error), never the body itself, and is not safe for concurrent use.
//
// The cache stores no policy. Authorization is always recomputed from the
// caller's frozen policy over the shared structural summary, so two policy
// handles can safely share one request-local memo.
type RequestAuditCache struct {
	entries [8]requestAuditEntry
	next    int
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

func auditKey(body []byte) (int, [32]byte) {
	return len(body), sha256.Sum256(body)
}

// lookup returns a hit only for the exact bytes, protocol and effective bound.
func (c *RequestAuditCache) lookup(body []byte, id ID, limit int64) (MediaSummary, bool, error, bool) {
	if c == nil {
		return MediaSummary{}, false, nil, false
	}
	length, digest := auditKey(body)
	for _, entry := range &c.entries {
		// Exact digest, length, protocol and effective bound. A cryptographic
		// collision over the same length is the only theoretical false hit.
		if entry.valid && entry.id == id && entry.limit == limit && entry.length == length && entry.digest == digest {
			return entry.summary, entry.sealed, entry.err, true
		}
	}
	return MediaSummary{}, false, nil, false
}

func (c *RequestAuditCache) store(body []byte, id ID, limit int64, summary MediaSummary, sealed bool, err error) {
	if c == nil {
		return
	}
	length, digest := auditKey(body)
	c.entries[c.next] = requestAuditEntry{
		id: id, limit: limit, length: length, digest: digest,
		summary: summary, sealed: sealed, err: err, valid: true,
	}
	c.next = (c.next + 1) % len(c.entries)
}

// InspectPrivacy is InspectRequestPrivacyWithin with request-local memoization.
// The returned summary is shared read-only; callers must not mutate it.
func (c *RequestAuditCache) InspectPrivacy(id ID, body []byte, limit int64) (MediaSummary, bool, error) {
	if summary, sealed, err, ok := c.lookup(body, id, limit); ok {
		return summary, sealed, err
	}
	summary, sealed, err := InspectRequestPrivacyWithin(id, body, limit)
	c.store(body, id, limit, summary, sealed, err)
	return summary, sealed, err
}

// InspectMedia is InspectRequestMediaWithin with request-local memoization.
func (c *RequestAuditCache) InspectMedia(id ID, body []byte, limit int64) (MediaSummary, error) {
	summary, _, err := c.InspectPrivacy(id, body, limit)
	return summary, err
}

type requestAuditCacheKey struct{}

// WithRequestAuditCache attaches one request-local audit memo to its context.
// It is used only by the privacy pipeline and the final dispatch checks, so
// every stage audits the exact outbound bytes it sees rather than a stored
// source verdict.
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
