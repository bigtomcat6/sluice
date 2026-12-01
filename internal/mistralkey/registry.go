// Package mistralkey remembers the Mistral billing kind of saved inference
// keys. It keeps only a SHA-256 digest as the map key and never logs or
// returns the key or a lookup error's content.
package mistralkey

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"time"
)

const (
	// Chat is a Vibe key; API is a Studio key.
	Chat = "chat"
	API  = "api"

	// ensureTimeout bounds one caller's wait for an in-flight whoami lookup.
	ensureTimeout = 3 * time.Second
	// failureBackoff prevents a permanently rejected key from repeating whoami
	// on every request.
	failureBackoff = 10 * time.Minute
)

type lookupFunc func(context.Context, string) (string, error)

type flight struct {
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	// waiters counts callers sharing this flight; tests use it to prove real
	// coalescing without wall-clock sleeps.
	waiters int
}

// registry is deliberately private: production code uses the package-level
// instance, while tests construct their own isolated registry.
type registry struct {
	mu      sync.Mutex
	kinds   map[[32]byte]string
	flights map[[32]byte]*flight
	retryAt map[[32]byte]time.Time
	lookup  lookupFunc
	now     func() time.Time
	timeout time.Duration
}

func newRegistry() *registry {
	return &registry{
		kinds:   make(map[[32]byte]string),
		flights: make(map[[32]byte]*flight),
		retryAt: make(map[[32]byte]time.Time),
		now:     time.Now,
		timeout: ensureTimeout,
	}
}

var defaultRegistry = newRegistry()

// Remember records a kind observed by the quota reader. Only chat and api are
// retained; other values leave an earlier observation in place.
func Remember(key, kind string) { defaultRegistry.Remember(key, kind) }

// Kind returns the remembered kind without any lookup or network access.
func Kind(key string) string { return defaultRegistry.Kind(key) }

// Ensure resolves a missing kind once for concurrent callers of the same key.
// It never waits longer than three seconds and returns early when ctx ends.
// Failures or answers past the single flight deadline make the key unknown and
// suppress another lookup for ten minutes.
func Ensure(ctx context.Context, key string) { defaultRegistry.Ensure(ctx, key) }

// SetLookup installs the whoami adapter and returns the previous one so a
// caller can restore it. The lookup must use the quota service's outbound
// client; this package never constructs an HTTP client.
func SetLookup(lookup func(context.Context, string) (string, error)) func(context.Context, string) (string, error) {
	return defaultRegistry.SetLookup(lookup)
}

func (r *registry) Remember(key, kind string) {
	if r == nil || key == "" {
		return
	}
	kind = normalize(kind)
	if kind == "" {
		return
	}
	digest := sha256.Sum256([]byte(key))
	r.mu.Lock()
	r.kinds[digest] = kind
	delete(r.retryAt, digest)
	r.mu.Unlock()
}

func (r *registry) Kind(key string) string {
	if r == nil || key == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(key))
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.kinds[digest]
}

func (r *registry) Ensure(ctx context.Context, key string) {
	if r == nil || key == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	digest := sha256.Sum256([]byte(key))
	r.mu.Lock()
	if r.kinds[digest] != "" {
		r.mu.Unlock()
		return
	}
	if until, ok := r.retryAt[digest]; ok && r.now().Before(until) {
		r.mu.Unlock()
		return
	}
	lookup, timeout := r.lookup, r.timeout
	wait := r.flights[digest]
	if wait == nil {
		if lookup == nil {
			// No adapter is configured yet; this is a composition fact, not a
			// vendor failure, so it must not start the ten-minute backoff.
			r.mu.Unlock()
			return
		}
		// The flight owns one deadline from this instant. Every caller waits on
		// it and the lookup receives it, so a late answer cannot outlive the
		// callers that already returned unknown.
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		wait = &flight{done: make(chan struct{}), ctx: ctx, cancel: cancel}
		r.flights[digest] = wait
		go r.resolve(digest, key, wait, lookup)
	}
	wait.waiters++
	r.mu.Unlock()

	select {
	case <-wait.done:
	case <-ctx.Done():
	case <-wait.ctx.Done():
	}
}

func (r *registry) resolve(digest [32]byte, key string, wait *flight, lookup lookupFunc) {
	defer wait.cancel()
	kind, err := lookup(wait.ctx, key)
	if err == nil {
		kind = normalize(kind)
	} else {
		kind = ""
	}
	late := wait.ctx.Err() != nil
	r.mu.Lock()
	if kind != "" && !late {
		// A quota read that completed while this lookup was in flight is newer
		// authoritative evidence; never replace it with a stale answer.
		if r.kinds[digest] == "" {
			r.kinds[digest] = kind
		}
	} else {
		// A failed lookup or an answer past the flight's single deadline leaves
		// the kind unknown and suppresses another lookup for ten minutes.
		r.retryAt[digest] = r.now().Add(failureBackoff)
	}
	delete(r.flights, digest)
	r.mu.Unlock()
	close(wait.done)
}

func (r *registry) SetLookup(lookup lookupFunc) lookupFunc {
	r.mu.Lock()
	previous := r.lookup
	r.lookup = lookup
	r.mu.Unlock()
	return previous
}

// normalize accepts only the two billing kinds, lowercased and trimmed.
func normalize(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case Chat:
		return Chat
	case API:
		return API
	}
	return ""
}
