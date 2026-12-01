package privacy

import "context"

// MemoryUsage is the read-only accounting of the published token store. Only
// bytes are reported: no session, value or replacement can leave the store.
type MemoryUsage struct {
	IdleBytes   int64
	ActiveBytes int64
}

// Usage reports the current token-store accounting under its own state lock.
// A destroyed or unavailable store reports false rather than zeros.
func (s *TokenStore) Usage() (MemoryUsage, bool) {
	if s == nil || s.tokenStoreState == nil {
		return MemoryUsage{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.destroyed {
		return MemoryUsage{}, false
	}
	return MemoryUsage{IdleBytes: s.idleBytes, ActiveBytes: s.activeBytes}, true
}

// ExpireIdle removes idle partitions whose TTL has passed at the store clock.
// It is exactly the cleanup beginContext performs on the next request, only
// earlier: the same expireLocked predicate and the same lock. Active leases
// and their canonical entries are unaffected. stillIdle, if set, must be a
// short in-memory check; it is called after the cancelable lock wait.
func (s *TokenStore) ExpireIdle(ctx context.Context, stillIdle func() bool) bool {
	if s == nil || s.tokenStoreState == nil || ctx == nil {
		return false
	}
	if err := s.mu.LockContext(ctx); err != nil {
		return false
	}
	defer s.mu.Unlock()
	if s.destroyed || (stillIdle != nil && !stillIdle()) || ctx.Err() != nil {
		return false
	}
	s.expireLocked(s.limits.now())
	return true
}

// StoreUsage reads the published token store without holding Service.mu while
// the store reports its own accounting. The pointer itself is only replaced at
// a committed key change; a stale snapshot is still a valid observation.
func (s *Service) StoreUsage() (MemoryUsage, bool) {
	if s == nil {
		return MemoryUsage{}, false
	}
	s.mu.Lock()
	store := s.store
	open := s.admissionOpen && !s.closed
	s.mu.Unlock()
	if !open || store == nil {
		return MemoryUsage{}, false
	}
	return store.Usage()
}

// ExpireIdle advances the same TTL cleanup a new request would perform. It
// never opens or closes admission and never changes the active request path.
func (s *Service) ExpireIdle(ctx context.Context, stillIdle func() bool) bool {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	store := s.store
	open := s.admissionOpen && !s.closed
	s.mu.Unlock()
	if !open || store == nil {
		return false
	}
	return store.ExpireIdle(ctx, stillIdle)
}
