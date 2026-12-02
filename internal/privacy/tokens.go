package privacy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Scope identifies one request's endpoint session. Only SessionHMAC
// partitions known-value visibility; LinkID is retained as metadata and never
// salts token identity or breaks continuity for the same SessionHMAC.
type Scope struct {
	SessionHMAC string
	LinkID      string
	// VibeAttribution carries the preparation provenance into the JSON
	// walker. It never changes token identity.
	VibeAttribution bool
}

const (
	tokenDomain     = "modelrouter/privacy-token/v1"
	tokenFormat     = "placeholder"
	tokenTagBytes   = 16
	minTokenKeySize = 16
)

var tokenBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

type tokenStoreState struct {
	mu     storeMutex
	key    []byte
	limits MemoryLimits

	tokens      map[string]*mappingEntry
	tokenRefs   map[string]int
	activeBytes int64

	partitions map[string]*idlePartition
	idleValues int
	idleBytes  int64

	// destroyed marks a candidate or preview store whose key was dropped. Every
	// operation fails closed so a stale pointer can never mask with a dead key.
	destroyed bool

	// Narrow test seams. They replace one HMAC output on this instance only;
	// production code leaves both nil.
	tagOverride       func(kind, value string) [16]byte
	shapeSeedOverride func(kind, value string) []byte
}

// TokenStore owns the derived tokens key, bounded idle session detector state,
// and collision index. It has no process-global state and no timers. The
// embedded state pointer keeps copies of the public value safe to print.
type TokenStore struct {
	*tokenStoreState
}

// NewTokenStore copies the derived tokens key. At least 128 bits are required.
func NewTokenStore(key []byte, limits MemoryLimits) (*TokenStore, error) {
	if len(key) < minTokenKeySize {
		return nil, invalidError()
	}
	return &TokenStore{tokenStoreState: &tokenStoreState{
		key:        append([]byte(nil), key...),
		limits:     limits.normalized(),
		tokens:     make(map[string]*mappingEntry),
		tokenRefs:  make(map[string]int),
		partitions: make(map[string]*idlePartition),
	}}, nil
}

func (s *TokenStore) tagFor(kind, value string) [16]byte {
	if s.tagOverride != nil {
		return s.tagOverride(kind, value)
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(tokenDomain))
	mac.Write([]byte{0})
	mac.Write([]byte(kind))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	mac.Write([]byte{0})
	mac.Write([]byte(tokenFormat))
	var tag [tokenTagBytes]byte
	copy(tag[:], mac.Sum(nil)[:tokenTagBytes])
	return tag
}

func (s *TokenStore) placeholderFor(kind, value string) string {
	tag := s.tagFor(kind, value)
	encoded := strings.ToLower(tokenBase32.EncodeToString(tag[:]))
	return "{{" + kind + "_" + encoded + "}}"
}

type mappingLeaseState struct {
	store       *TokenStore
	scope       Scope
	policy      Policy
	mappings    map[string]*mappingEntry
	published   map[string]bool
	known       *knownIndex
	activeBytes int64
	closed      bool
}

// MappingLease is one request's active mapping. It can recognize its
// session's retired known values, but only mappings actually created by this
// lease can be restored.
type MappingLease struct {
	*mappingLeaseState
}

// Replace returns this key/kind/value's stable replacement. Format-preserving
// mode is used only when the frozen policy asks for it and the value qualifies;
// otherwise it falls back to the normal placeholder.
func (l *MappingLease) Replace(kind, value string) (string, error) {
	if l == nil || l.mappingLeaseState == nil || l.store == nil || l.store.tokenStoreState == nil {
		return "", unavailableError()
	}
	if !validCandidateKind(kind) || value == "" || !utf8.ValidString(value) {
		return "", invalidError()
	}
	store := l.store
	store.mu.Lock()
	defer store.mu.Unlock()
	if l.closed || store.destroyed {
		return "", unavailableError()
	}
	if l.policy.data == nil || !l.policy.data.settings.Enabled {
		return "", unavailableError()
	}

	replacement, err := l.replacementLocked(kind, value)
	if err != nil {
		return "", err
	}
	if existing := l.mappings[replacement]; existing != nil {
		if existing.kind != kind || existing.value != value {
			return "", invalidError()
		}
		return replacement, nil
	}

	// An existing binding must match before any allocation or retain. The
	// canonical immutable entry is reused so identical bindings share one
	// owned original across leases and idle partitions.
	canonical, exists := store.tokens[replacement]
	if exists && (canonical.kind != kind || canonical.value != value) {
		return "", invalidError()
	}
	size := mappingEntrySize(kind, value, replacement)
	if exists {
		size = canonical.size
	}
	// Every lease still pays the entry cost against both budgets.
	if store.activeBytes+size > store.limits.ActiveBytes {
		return "", unavailableError()
	}
	// Reserve the store-wide active budget before allocating owned copies.
	store.activeBytes += size
	entry := canonical
	if !exists {
		entry = newMappingEntry(kind, value, replacement)
	}
	entry = store.retainTokenLocked(replacement, entry)
	// Use the canonical replacement as the lease key as well, so a shared
	// binding does not retain a second per-lease copy of the same string.
	l.mappings[entry.replacement] = entry
	l.activeBytes += entry.size
	if l.knownEligibleLocked(entry.kind, entry.value) {
		l.known.add(entry.kind, entry.value)
	}
	return entry.replacement, nil
}

func (l *MappingLease) replacementLocked(kind, value string) (string, error) {
	if l.policy.data != nil && l.policy.data.settings.PreserveFormat {
		formatted, ok, err := l.store.shapeReplacement(kind, value)
		if err != nil {
			return "", err
		}
		if ok {
			return formatted, nil
		}
	}
	return l.store.placeholderFor(kind, value), nil
}

// PublishKnown retires this lease's not-yet-published mappings into the
// session's bounded idle detector state. It is idempotent. A failed publish
// changes no idle state and leaves the active lease intact.
func (l *MappingLease) PublishKnown() error {
	if l == nil || l.mappingLeaseState == nil || l.store == nil || l.store.tokenStoreState == nil {
		return unavailableError()
	}
	store := l.store
	store.mu.Lock()
	defer store.mu.Unlock()
	if l.closed || store.destroyed {
		return unavailableError()
	}
	entries := make([]*mappingEntry, 0, len(l.mappings))
	for replacement, entry := range l.mappings {
		if !l.published[replacement] {
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	if err := store.publishIdleLocked(l.scope.SessionHMAC, entries, store.limits.now()); err != nil {
		return err
	}
	for _, entry := range entries {
		l.published[entry.replacement] = true
	}
	return nil
}

// Close releases this lease's active reservations. Repeated and concurrent
// Close calls are safe. Published idle state and every other lease remain.
func (l *MappingLease) Close() {
	if l == nil || l.mappingLeaseState == nil || l.store == nil || l.store.tokenStoreState == nil {
		return
	}
	store := l.store
	store.mu.Lock()
	defer store.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	for replacement, entry := range l.mappings {
		store.releaseTokenLocked(replacement)
		store.activeBytes -= entry.size
	}
	l.mappings = nil
	l.published = nil
	l.known = nil
	l.activeBytes = 0
}

// snapshotMappings is the private lease-read view later restoration code
// consumes. It contains only mappings created by this request lease, never
// the session's retired history. It returns nil only when the lease is closed
// or unavailable; an open lease with no mappings returns an empty map.
func (l *MappingLease) snapshotMappings() map[string]string {
	if l == nil || l.mappingLeaseState == nil || l.store == nil || l.store.tokenStoreState == nil {
		return nil
	}
	store := l.store
	store.mu.Lock()
	defer store.mu.Unlock()
	if l.closed || store.destroyed {
		return nil
	}
	out := make(map[string]string, len(l.mappings))
	for replacement, entry := range l.mappings {
		out[replacement] = entry.value
	}
	return out
}

// destroy drops this store's derived key and all retained state. It is used
// only for candidate and preview stores that were never handed to a live
// request, so no lease can still reference them. It is idempotent.
func (s *TokenStore) destroy() {
	if s == nil || s.tokenStoreState == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.destroyed = true
	zeroBytes(s.key)
	s.key = nil
	s.tokens = nil
	s.tokenRefs = nil
	s.partitions = nil
	s.activeBytes = 0
	s.idleValues = 0
	s.idleBytes = 0
	s.tagOverride = nil
	s.shapeSeedOverride = nil
}

func (s TokenStore) String() string {
	if s.tokenStoreState == nil {
		return "privacy.TokenStore{uninitialized}"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("privacy.TokenStore{idle_partitions:%d idle_values:%d}", len(s.partitions), s.idleValues)
}

func (s TokenStore) GoString() string { return s.String() }

// MarshalJSON emits only an empty object, never keys, originals, or maps.
func (TokenStore) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

func (l MappingLease) String() string {
	if l.mappingLeaseState == nil || l.store == nil || l.store.tokenStoreState == nil {
		return "privacy.MappingLease{uninitialized}"
	}
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	return fmt.Sprintf("privacy.MappingLease{active:%d published:%d closed:%t}", len(l.mappings), len(l.published), l.closed)
}

func (l MappingLease) GoString() string { return l.String() }

// MarshalJSON emits only an empty object, never this lease's originals.
func (MappingLease) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }
