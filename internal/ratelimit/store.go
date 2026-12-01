package ratelimit

import (
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// Handle binds one Prepare result to its owning store entry and generation.
// The zero Handle is always invalid and safe to observe.
type Handle struct {
	store      *Store
	slot       *entry
	generation uint64
}

type entry struct {
	key         string
	generation  uint64
	sequence    uint64
	createdAt   time.Time
	observation Observation
	observed    bool
}

// Store is one process-local, bounded, credential-scoped observation index.
// Every method is safe for concurrent use.
type Store struct {
	mu         sync.Mutex
	maxEntries int
	maxAge     time.Duration
	now        func() time.Time
	secret     []byte
	entries    map[string]*entry
	nextSeq    uint64
}

func NewStore() (*Store, error) {
	return newStore(maxEntries, maxAge, time.Now, cryptorand.Reader)
}

func newStore(maxEntries int, maxAge time.Duration, now func() time.Time, random io.Reader) (*Store, error) {
	if maxEntries <= 0 || maxAge <= 0 || now == nil || random == nil {
		return nil, errors.New("ratelimit: invalid store configuration")
	}
	secret := make([]byte, 32)
	if _, err := io.ReadFull(random, secret); err != nil {
		return nil, errors.New("ratelimit: random source failed")
	}
	return &Store{
		maxEntries: maxEntries,
		maxAge:     maxAge,
		now:        now,
		secret:     secret,
		entries:    make(map[string]*entry, maxEntries),
	}, nil
}

// Prepare proves the final request identity and returns the entry handle. An
// unprovable request returns the zero Handle without producing an error.
func (s *Store) Prepare(target Target, req *http.Request) Handle {
	if s == nil {
		return Handle{}
	}
	endpoint, digest, ok := finalIdentity(s.secret, req)
	if !ok {
		return Handle{}
	}
	key := observationKey(target, endpoint, digest)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, exists := s.entries[key]; exists {
		if !s.expiredLocked(current, now) {
			return Handle{store: s, slot: current, generation: current.generation}
		}
		s.removeLocked(key, current)
	}
	if len(s.entries) >= s.maxEntries {
		s.evictLocked(now)
	}
	s.nextSeq++
	current := &entry{key: key, generation: 1, sequence: s.nextSeq, createdAt: now}
	s.entries[key] = current
	return Handle{store: s, slot: current, generation: current.generation}
}

// Observe replaces all three windows for a live handle. A late handle whose
// entry was evicted or expired cannot create or revive an entry.
func (s *Store) Observe(handle Handle, observation Observation) {
	if s == nil || handle.store != s || handle.slot == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current := handle.slot
	if current.generation != handle.generation || s.entries[current.key] != current {
		return
	}
	current.observation = observation
	current.observed = true
}

// Snapshot returns only windows that still have a future reset and a live
// observation. It never creates an entry or extends one.
func (s *Store) Snapshot(target Target, req *http.Request, now time.Time) (Observation, bool) {
	if s == nil {
		return Observation{}, false
	}
	endpoint, digest, ok := finalIdentity(s.secret, req)
	if !ok {
		return Observation{}, false
	}
	key := observationKey(target, endpoint, digest)
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.entries[key]
	if current == nil || !current.observed || !now.Before(current.observation.ObservedAt.Add(s.maxAge)) {
		return Observation{}, false
	}
	requests, requestsOK := liveWindow(current.observation.Requests, now)
	tokens, tokensOK := liveWindow(current.observation.Tokens, now)
	projectTokens, projectTokensOK := liveWindow(current.observation.ProjectTokens, now)
	if !requestsOK && !tokensOK && !projectTokensOK {
		return Observation{}, false
	}
	return Observation{ObservedAt: current.observation.ObservedAt, Requests: requests, Tokens: tokens, ProjectTokens: projectTokens}, true
}

func liveWindow(window Window, now time.Time) (Window, bool) {
	if !windowLive(window, now) {
		return Window{}, false
	}
	return window, true
}

func windowLive(window Window, now time.Time) bool {
	return !window.ResetAt.IsZero() && now.Before(window.ResetAt)
}

func (s *Store) expiredLocked(current *entry, now time.Time) bool {
	if !current.observed {
		return !now.Before(current.createdAt.Add(s.maxAge))
	}
	if !now.Before(current.observation.ObservedAt.Add(s.maxAge)) {
		return true
	}
	// An observed entry with no future reset window can never satisfy Snapshot,
	// so it is reclaimable before its TTL like a fully expired observation.
	return !anyLiveWindow(current.observation, now)
}

func anyLiveWindow(observation Observation, now time.Time) bool {
	return windowLive(observation.Requests, now) ||
		windowLive(observation.Tokens, now) ||
		windowLive(observation.ProjectTokens, now)
}

func (s *Store) evictLocked(now time.Time) {
	var victim *entry
	for _, current := range s.entries {
		if s.expiredLocked(current, now) {
			victim = current
			break
		}
		if victim == nil || current.sequence < victim.sequence {
			victim = current
		}
	}
	if victim != nil {
		s.removeLocked(victim.key, victim)
	}
}

func (s *Store) removeLocked(key string, current *entry) {
	delete(s.entries, key)
	current.generation++
}

func observationKey(target Target, endpoint, digest string) string {
	size := len(target.Revision) + len(target.ProviderID) + len(target.UpstreamModel) + len(endpoint) + len(digest) + 5*8
	key := make([]byte, 0, size)
	for _, part := range []string{target.Revision, target.ProviderID, target.UpstreamModel, endpoint, digest} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		key = append(key, length[:]...)
		key = append(key, part...)
	}
	return string(key)
}
