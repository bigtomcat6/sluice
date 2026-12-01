package pii

// DetectionStats is the read-only accounting of one detector's in-memory
// detection cache. Entries and Bytes are a point-in-time snapshot; Hits,
// Misses and Evictions are cumulative for the cache instance's process lifetime
// and cover every session, key and generation the cache has seen. Hits+Misses
// is every whole-text lookup call (normal Find and cache-only reuse), not unique
// texts: a text looked up twice counts twice, as when a partial-hit request
// rechecks it in the worker. Misses includes absent entries, foreign/stale
// scopes and corrupt same-scope data; only a served entry is a hit. Evictions
// counts each LRU victim removed because of an entry or byte bound, including
// one trimmed while loading a snapshot, but not an oversized entry rejected
// before insertion (no victim was cached). ResetCache, fence, key-scoping and
// Close do not count as evictions. Counters are not persisted and survive
// ResetCache as observations; a new process or cache instance starts at zero.
type DetectionStats struct {
	Entries   int
	Bytes     int64
	Hits      uint64
	Misses    uint64
	Evictions uint64
}

// CacheStats reports the charged in-memory detection cache size under its own
// lock. It performs no I/O.
func (c *detectionCache) CacheStats() DetectionStats {
	if c == nil {
		return DetectionStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return DetectionStats{
		Entries:   len(c.entries),
		Bytes:     c.bytes,
		Hits:      c.hits,
		Misses:    c.misses,
		Evictions: c.evictions,
	}
}

// DetectionCacheStats reports this backend's current in-memory detection cache
// accounting. It performs no I/O.
func (b *Backend) DetectionCacheStats() DetectionStats {
	if b == nil {
		return DetectionStats{}
	}
	return b.cache.CacheStats()
}

// DetectionCacheStats reports this Guard backend's current in-memory detection
// cache accounting. It performs no I/O. The Go and optional ORT caches are
// independent, so their counters add: Hits/Misses/Evictions here are the sum of
// both engines' live lookups and capacity evictions, while Entries/Bytes is the
// sum of what each independent cache currently retains. Because the ORT cache is
// created lazily, an unused optional engine reports nothing.
func (b *GuardBackend) DetectionCacheStats() DetectionStats {
	if b == nil {
		return DetectionStats{}
	}
	stats := b.cache.CacheStats()
	// Read the already-attached optional cache even while it is sealed or
	// closed: a ResetCache/Close in progress must not make cumulative counters
	// appear to decrease. This never attaches a cold namespace or performs I/O.
	if cache := b.attachedORTCache(); cache != nil {
		ort := cache.CacheStats()
		stats.Entries += ort.Entries
		stats.Bytes += ort.Bytes
		stats.Hits += ort.Hits
		stats.Misses += ort.Misses
		stats.Evictions += ort.Evictions
	}
	return stats
}

// ModelLoaded reports whether this process currently holds the parsed Guard
// model. A live helper process is not a proxy: the default AstrLink Guard loads
// its weights in-process, and the PrivacyFilter helper's liveness says nothing
// about Guard. The read takes only the detector lock and performs no I/O.
func (b *GuardBackend) ModelLoaded() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.model != nil || b.ortModel != nil
}
