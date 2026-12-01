package pii

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestDetectionCacheCapacityConstants(t *testing.T) {
	if cacheMaxEntries != 200000 {
		t.Fatalf("cacheMaxEntries = %d, want 200000", cacheMaxEntries)
	}
	if cacheMaxBytes != 64<<20 {
		t.Fatalf("cacheMaxBytes = %d, want %d", cacheMaxBytes, int64(64<<20))
	}
	if cacheSaveInterval != 30*time.Second {
		t.Fatalf("cacheSaveInterval = %s, want 30s", cacheSaveInterval)
	}
}

func TestDetectionCacheStatsReportsChargedBytes(t *testing.T) {
	cache := newDetectionCache("", nil)
	stats := cache.CacheStats()
	if stats != (DetectionStats{}) {
		t.Fatalf("fresh cache stats = "+statsText(stats), stats)
	}

	cache.mu.Lock()
	cache.loaded = true
	entry := cacheEntry{spans: nil, cost: 1234}
	cache.putLocked(entry)
	cache.mu.Unlock()
	stats = cache.CacheStats()
	if stats.Entries != 1 || stats.Bytes != 1234 {
		t.Fatalf("cache stats after put = "+statsText(stats), stats)
	}
	if stats.Hits != 0 || stats.Misses != 0 || stats.Evictions != 0 {
		t.Fatalf("fresh counters changed = "+statsText(stats), stats)
	}

	var nilCache *detectionCache
	if stats := nilCache.CacheStats(); stats != (DetectionStats{}) {
		t.Fatalf("nil cache stats = "+statsText(stats), stats)
	}
}

// TestDetectionCacheCumulativeCounters pins one exact counter increment per
// lookup and proves ResetCache removes entries without rewinding the lifetime
// observations.
func TestDetectionCacheCumulativeCounters(t *testing.T) {
	cache := newDetectionCache("", nil)
	key, err := deriveCacheKey([]byte(strings.Repeat("u", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
	if err != nil {
		t.Fatalf("case=counter-key-failed")
	}
	cache.use(key)
	generation := cache.generationNow()
	spans := []privacy.Found{{Start: 3, End: 8, Label: "private_person"}}
	cache.put(key, "hi Alice", spans, generation)
	stats := cache.CacheStats()
	if stats.Entries != 1 || stats.Bytes != cacheEntryCost(spans) {
		t.Fatalf("counter fixture stats = "+statsText(stats), stats)
	}
	if stats.Hits != 0 || stats.Misses != 0 || stats.Evictions != 0 {
		t.Fatalf("fresh counter fixture = "+statsText(stats), stats)
	}

	if _, ok := cache.get(key, "hi Alice", generation); !ok {
		t.Fatal("case=counter-hit-missing")
	}
	if _, ok := cache.get(key, "absent", generation); ok {
		t.Fatal("case=counter-absent-hit")
	}
	if _, ok := cache.get(key, "hi Alice", generation+1); ok {
		t.Fatal("case=counter-stale-hit")
	}
	stats = cache.CacheStats()
	if stats.Hits != 1 || stats.Misses != 2 || stats.Evictions != 0 {
		t.Fatalf("lookup counters = "+statsText(stats), stats)
	}

	// The cache-only reuse half uses the same lookup, so its per-text results
	// join the same denominator.
	matches, hits, malformed := cacheOnlyMatches(cache, key, generation, []string{"hi Alice", "absent"})
	if len(matches) != 2 || countTrue(hits) != 1 || countTrue(malformed) != 0 {
		t.Fatalf("cache-only shape hits=%d malformed=%d", countTrue(hits), countTrue(malformed))
	}
	stats = cache.CacheStats()
	if stats.Hits != 2 || stats.Misses != 3 || stats.Evictions != 0 {
		t.Fatalf("cache-only counters = "+statsText(stats), stats)
	}

	// A reset clears entries and bytes; the cumulative observations survive so
	// the log still shows the process's lookup history.
	cache.mu.Lock()
	cache.resetMemoryLocked()
	cache.mu.Unlock()
	stats = cache.CacheStats()
	if stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("reset retained entries = "+statsText(stats), stats)
	}
	if stats.Hits != 2 || stats.Misses != 3 || stats.Evictions != 0 {
		t.Fatalf("reset rewound counters = "+statsText(stats), stats)
	}
}

// TestGuardDetectionCacheStatsSumsIndependentEngines proves the Go and ORT
// caches stay independent while the public accounting is their sum.
func TestGuardDetectionCacheStatsSumsIndependentEngines(t *testing.T) {
	goCache := newDetectionCache("", nil)
	ortCache := newDetectionCache("", nil)
	guard := &GuardBackend{cache: goCache, ortCache: ortCache}
	key, err := deriveCacheKey([]byte(strings.Repeat("v", 32)), privacy.ModelIdentity{ModelSHA256: "m", DetectorVersion: "v1"})
	if err != nil {
		t.Fatalf("case=engine-key-failed")
	}
	goCache.use(key)
	ortCache.use(key)
	goGeneration := goCache.generationNow()
	ortGeneration := ortCache.generationNow()
	goCache.put(key, "hi Alice", []privacy.Found{{Start: 3, End: 8, Label: "private_person"}}, goGeneration)
	ortCache.put(key, "hi Bob", []privacy.Found{{Start: 3, End: 6, Label: "private_person"}}, ortGeneration)
	if _, ok := goCache.get(key, "hi Alice", goGeneration); !ok {
		t.Fatal("case=engine-go-hit-missing")
	}
	if _, ok := goCache.get(key, "absent", goGeneration); ok {
		t.Fatal("case=engine-go-miss-hit")
	}
	if _, ok := ortCache.get(key, "absent", ortGeneration); ok {
		t.Fatal("case=engine-ort-miss-hit")
	}

	stats := guard.DetectionCacheStats()
	if stats.Entries != 2 || stats.Hits != 1 || stats.Misses != 2 || stats.Evictions != 0 {
		t.Fatalf("guard aggregate = "+statsText(stats), stats)
	}
	goStats, ortStats := goCache.CacheStats(), ortCache.CacheStats()
	if goStats.Entries != 1 || goStats.Hits != 1 || goStats.Misses != 1 {
		t.Fatalf("go cache = "+statsText(goStats), goStats)
	}
	if ortStats.Entries != 1 || ortStats.Hits != 0 || ortStats.Misses != 1 {
		t.Fatalf("ort cache = "+statsText(ortStats), ortStats)
	}

	// A hit in the optional engine must not disturb the Go engine's counters.
	if _, ok := ortCache.get(key, "hi Bob", ortGeneration); !ok {
		t.Fatal("case=engine-ort-hit-missing")
	}
	if refresh := goCache.CacheStats(); refresh != goStats {
		t.Fatalf("go cache changed by ort hit = "+statsText(refresh), refresh)
	}
	if refresh := guard.DetectionCacheStats(); refresh.Hits != 2 || refresh.Misses != 2 {
		t.Fatalf("guard aggregate after ort hit = "+statsText(refresh), refresh)
	}

	// A sealed or closing optional cache is still an attached cache: its
	// cumulative counters must remain visible rather than appearing to drop
	// during ResetCache/Close. No new attachment or I/O may happen.
	guard.ortCacheMu.Lock()
	guard.ortCacheSeals = 1
	guard.ortCacheMu.Unlock()
	want := goCache.CacheStats()
	ortNow := ortCache.CacheStats()
	want.Entries += ortNow.Entries
	want.Bytes += ortNow.Bytes
	want.Hits += ortNow.Hits
	want.Misses += ortNow.Misses
	want.Evictions += ortNow.Evictions
	if got := guard.DetectionCacheStats(); got != want {
		t.Fatalf("sealed guard aggregate = "+statsText(got)+" want="+statsText(want), got)
	}
	guard.ortCacheMu.Lock()
	guard.ortCacheSeals = 0
	guard.ortCacheMu.Unlock()
}

func TestGuardModelLoadedFollowsActualModel(t *testing.T) {
	var nilGuard *GuardBackend
	if nilGuard.ModelLoaded() {
		t.Fatal("nil guard reported a loaded model")
	}
	if stats := nilGuard.DetectionCacheStats(); stats != (DetectionStats{}) {
		t.Fatalf("nil guard cache stats = "+statsText(stats), stats)
	}

	guard := &GuardBackend{cache: newDetectionCache("", nil)}
	if guard.ModelLoaded() {
		t.Fatal("guard without a model reported loaded")
	}
	// The in-process model pointer is the actual loaded state; a helper process
	// from the other detector is deliberately not consulted.
	guard.model = &guardModel{}
	if !guard.ModelLoaded() {
		t.Fatal("installed model not reported loaded")
	}
	guard.dropModel()
	if guard.ModelLoaded() {
		t.Fatal("dropped model still reported loaded")
	}
}

func TestBackendDetectionCacheStats(t *testing.T) {
	var nilBackend *Backend
	if stats := nilBackend.DetectionCacheStats(); stats != (DetectionStats{}) {
		t.Fatalf("nil backend cache stats = "+statsText(stats), stats)
	}
	backend := &Backend{cache: newDetectionCache("", nil)}
	if stats := backend.DetectionCacheStats(); stats != (DetectionStats{}) {
		t.Fatalf("fresh backend cache stats = "+statsText(stats), stats)
	}
}

// statsText renders the fixed counters without a diagnostic format verb.
func statsText(stats DetectionStats) string {
	return "entries=" + itoa(stats.Entries) + " bytes=" + itoa(int(stats.Bytes)) +
		" hits=" + strconv.FormatUint(stats.Hits, 10) +
		" misses=" + strconv.FormatUint(stats.Misses, 10) +
		" evictions=" + strconv.FormatUint(stats.Evictions, 10)
}
